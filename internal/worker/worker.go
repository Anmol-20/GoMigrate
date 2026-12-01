// Package worker runs durable migration jobs from the metadata database.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Anmol-20/gomigrate/internal/jobqueue"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
)

var (
	ErrInvalidConfig   = errors.New("invalid migration worker configuration")
	ErrShutdownTimeout = errors.New("migration worker shutdown timed out")
)

type Queue interface {
	AcquireWorkerLock(ctx context.Context, workerID string) (func(), error)
	ClaimNext(ctx context.Context, workerID string, lease time.Duration) (*jobqueue.Job, error)
	ExtendLease(ctx context.Context, jobID int64, workerID string, lease time.Duration) error
	Complete(ctx context.Context, jobID int64, workerID string) error
	Fail(ctx context.Context, jobID int64, workerID, message string) error
	RequireReconciliation(ctx context.Context, jobID int64, workerID, message string) error
}

type ExecutionProcessor interface {
	ExecuteExisting(ctx context.Context, executionID int64) (*migrationexecution.Execution, error)
	RecoverExisting(ctx context.Context, executionID int64) (*migrationexecution.Execution, error)
	GetByID(ctx context.Context, executionID int64) (*migrationexecution.Execution, error)
}

type Config struct {
	WorkerID          string
	PollInterval      time.Duration
	LeaseDuration     time.Duration
	HeartbeatInterval time.Duration
	MaxConcurrentJobs int
	ShutdownTimeout   time.Duration
	FinalizeTimeout   time.Duration
}

func DefaultConfig(workerID string) Config {
	return Config{
		WorkerID:          workerID,
		PollInterval:      time.Second,
		LeaseDuration:     60 * time.Second,
		HeartbeatInterval: 15 * time.Second,
		MaxConcurrentJobs: 1,
		ShutdownTimeout:   2 * time.Minute,
		FinalizeTimeout:   5 * time.Second,
	}
}

func (c Config) Validate() error {
	if strings.TrimSpace(c.WorkerID) == "" || len(c.WorkerID) > 128 {
		return fmt.Errorf("%w: worker ID must contain 1 to 128 characters", ErrInvalidConfig)
	}
	if c.PollInterval < 100*time.Millisecond || c.PollInterval > time.Minute {
		return fmt.Errorf("%w: poll interval must be between 100ms and 1m", ErrInvalidConfig)
	}
	if err := jobqueue.ValidateWorkerLease(c.WorkerID, c.LeaseDuration); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	if c.HeartbeatInterval < 100*time.Millisecond || c.HeartbeatInterval*2 >= c.LeaseDuration {
		return fmt.Errorf("%w: heartbeat interval must be at least 100ms and less than half the lease duration", ErrInvalidConfig)
	}
	if c.MaxConcurrentJobs != 1 {
		return fmt.Errorf("%w: this release supports one active job because execution uses a shared validation database lock", ErrInvalidConfig)
	}
	if c.ShutdownTimeout < time.Second || c.ShutdownTimeout > 10*time.Minute {
		return fmt.Errorf("%w: shutdown timeout must be between 1s and 10m", ErrInvalidConfig)
	}
	if c.FinalizeTimeout < time.Second || c.FinalizeTimeout > time.Minute {
		return fmt.Errorf("%w: finalize timeout must be between 1s and 1m", ErrInvalidConfig)
	}
	return nil
}

type Worker struct {
	queue     Queue
	processor ExecutionProcessor
	config    Config
	logger    *log.Logger

	mu          sync.Mutex
	active      map[int64]context.CancelFunc
	lockRelease func()
}

func New(queue Queue, processor ExecutionProcessor, config Config, logger *log.Logger) (*Worker, error) {
	if queue == nil || processor == nil {
		return nil, fmt.Errorf("%w: queue and execution processor are required", ErrInvalidConfig)
	}
	if err := config.Validate(); err != nil {
		return nil, err
	}
	if logger == nil {
		logger = log.Default()
	}
	return &Worker{
		queue: queue, processor: processor, config: config,
		logger: logger, active: make(map[int64]context.CancelFunc),
	}, nil
}

// Run polls until ctx is cancelled. Cancellation stops new claims; active jobs
// are allowed to finish until ShutdownTimeout, after which their contexts are
// cancelled. Any uncertain DDL outcome is marked RECONCILIATION_REQUIRED.
func (w *Worker) Run(ctx context.Context) error {
	if ctx == nil {
		return fmt.Errorf("%w: context is required", ErrInvalidConfig)
	}

	releaseWorkerLock, err := w.queue.AcquireWorkerLock(ctx, w.config.WorkerID)
	if err != nil {
		return fmt.Errorf("acquire singleton worker lock: %w", err)
	}
	w.mu.Lock()
	w.lockRelease = releaseWorkerLock
	w.mu.Unlock()

	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()

	var wg sync.WaitGroup
	var runErr error

	for {
		if ctx.Err() != nil {
			break
		}

		w.mu.Lock()
		activeCount := len(w.active)
		w.mu.Unlock()

		if activeCount < w.config.MaxConcurrentJobs {
			job, err := w.queue.ClaimNext(ctx, w.config.WorkerID, w.config.LeaseDuration)
			if err != nil {
				if ctx.Err() == nil {
					runErr = fmt.Errorf("claim migration job: %w", err)
				}
				break
			}
			if job != nil {
				if job.ID <= 0 || job.ExecutionID <= 0 {
					runErr = fmt.Errorf("claimed migration job has invalid identifiers")
					break
				}
				jobCtx, cancel := context.WithCancel(context.Background())
				w.mu.Lock()
				w.active[job.ID] = cancel
				w.mu.Unlock()

				wg.Add(1)
				go func(claimed *jobqueue.Job) {
					defer wg.Done()
					defer func() {
						w.mu.Lock()
						delete(w.active, claimed.ID)
						w.mu.Unlock()
					}()
					w.process(jobCtx, cancel, claimed)
				}(job)
				continue
			}
		}

		select {
		case <-ctx.Done():
			break
		case <-ticker.C:
			continue
		}
		if ctx.Err() != nil {
			break
		}
	}

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(w.config.ShutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
		w.releaseSingletonLock()
		return runErr
	case <-timer.C:
		w.logger.Printf("worker %s: graceful shutdown deadline reached; cancelling active jobs", w.config.WorkerID)
		w.mu.Lock()
		for _, cancel := range w.active {
			cancel()
		}
		w.mu.Unlock()
	}

	secondTimer := time.NewTimer(w.config.ShutdownTimeout)
	defer secondTimer.Stop()
	select {
	case <-done:
		w.releaseSingletonLock()
		return runErr
	case <-secondTimer.C:
		// Keep the singleton lock held if a handler did not stop. Releasing it
		// while a job goroutine may still be executing could admit a second
		// worker and create concurrent DDL activity. Process exit releases the
		// MySQL session lock.
		return errors.Join(runErr, ErrShutdownTimeout)
	}
}

func (w *Worker) releaseSingletonLock() {
	w.mu.Lock()
	release := w.lockRelease
	w.lockRelease = nil
	w.mu.Unlock()
	if release != nil {
		release()
	}
}

func (w *Worker) process(jobCtx context.Context, cancel context.CancelFunc, job *jobqueue.Job) {
	defer cancel()
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan struct{})
	heartbeatErr := make(chan error, 1)

	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(w.config.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				heartbeatCtx, heartbeatCancel := context.WithTimeout(
					context.Background(), w.config.FinalizeTimeout,
				)
				err := w.queue.ExtendLease(
					heartbeatCtx, job.ID, w.config.WorkerID, w.config.LeaseDuration,
				)
				heartbeatCancel()
				if err != nil {
					heartbeatErr <- err
					cancel()
					return
				}
			}
		}
	}()

	w.logger.Printf(
		"worker %s: processing job %d (%s), execution %d",
		w.config.WorkerID, job.ID, job.Type, job.ExecutionID,
	)

	execution, processErr := w.dispatch(jobCtx, job)

	close(stopHeartbeat)
	<-heartbeatDone

	select {
	case err := <-heartbeatErr:
		// Ownership is uncertain. Do not attempt to complete/fail using a
		// possibly expired lease; ClaimNext will move it to reconciliation.
		w.logger.Printf("worker %s: lost heartbeat for job %d: %v", w.config.WorkerID, job.ID, err)
		return
	default:
	}

	finalizeCtx, finalizeCancel := context.WithTimeout(context.Background(), w.config.FinalizeTimeout)
	defer finalizeCancel()

	if execution == nil && processErr != nil {
		loaded, err := w.processor.GetByID(finalizeCtx, job.ExecutionID)
		if err == nil {
			execution = loaded
		}
	}

	if execution != nil && execution.Status == migrationexecution.ExecutionCompleted {
		if err := w.queue.Complete(finalizeCtx, job.ID, w.config.WorkerID); err != nil {
			w.logger.Printf("worker %s: complete job %d: %v", w.config.WorkerID, job.ID, err)
			return
		}
		w.logger.Printf("worker %s: completed job %d", w.config.WorkerID, job.ID)
		return
	}

	// Cancellation or an uncertain/non-terminal execution state can mean that
	// DDL committed but its metadata transition did not. Require reconciliation.
	if jobCtx.Err() != nil ||
		execution == nil ||
		(execution.Status != migrationexecution.ExecutionFailed &&
			execution.Status != migrationexecution.ExecutionCancelled) ||
		executionHasUncertainOperation(execution) {
		message := "execution outcome is uncertain; schema reconciliation is required before any further action"
		if processErr != nil {
			message = processErr.Error() + "; " + message
		}
		if err := w.queue.RequireReconciliation(finalizeCtx, job.ID, w.config.WorkerID, message); err != nil {
			w.logger.Printf("worker %s: mark job %d for reconciliation: %v", w.config.WorkerID, job.ID, err)
		}
		return
	}

	message := execution.ErrorMessage
	if message == "" && processErr != nil {
		message = processErr.Error()
	}
	if message == "" {
		message = "migration execution ended with status " + execution.Status
	}
	if err := w.queue.Fail(finalizeCtx, job.ID, w.config.WorkerID, message); err != nil {
		w.logger.Printf("worker %s: fail job %d: %v", w.config.WorkerID, job.ID, err)
		return
	}
	w.logger.Printf("worker %s: job %d failed: %s", w.config.WorkerID, job.ID, message)
}

// executionHasUncertainOperation detects operations that reached a DDL attempt
// but do not have a clean COMPLETED/SKIPPED outcome. A FAILED execution with a
// FAILED or RUNNING operation must be reconciled before another job can touch
// the shared validation database.
func executionHasUncertainOperation(execution *migrationexecution.Execution) bool {
	if execution == nil {
		return true
	}
	for _, operation := range execution.Operations {
		if operation.Status == migrationexecution.OperationRunning ||
			operation.Status == migrationexecution.OperationFailed {
			return true
		}
	}
	return false
}

func (w *Worker) dispatch(ctx context.Context, job *jobqueue.Job) (*migrationexecution.Execution, error) {
	switch job.Type {
	case jobqueue.TypeExecute:
		return w.processor.ExecuteExisting(ctx, job.ExecutionID)
	case jobqueue.TypeRecover:
		return w.processor.RecoverExisting(ctx, job.ExecutionID)
	default:
		return nil, fmt.Errorf("unsupported migration job type %q", job.Type)
	}
}
