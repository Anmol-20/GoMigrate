package worker

import (
	"context"
	"errors"
	"io"
	"log"
	"sync"
	"testing"
	"time"

	"github.com/Anmol-20/gomigrate/internal/jobqueue"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
)

type fakeQueue struct {
	mu             sync.Mutex
	jobs           []*jobqueue.Job
	claimed        []int64
	completed      []int64
	failed         map[int64]string
	reconciliation map[int64]string
	extendErr      error
	claimErr       error
	workerLockErr  error
	lockReleased   int
}

func (q *fakeQueue) AcquireWorkerLock(context.Context, string) (func(), error) {
	if q.workerLockErr != nil {
		return nil, q.workerLockErr
	}
	return func() {
		q.mu.Lock()
		q.lockReleased++
		q.mu.Unlock()
	}, nil
}

func (q *fakeQueue) ClaimNext(_ context.Context, _ string, _ time.Duration) (*jobqueue.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.claimErr != nil {
		return nil, q.claimErr
	}
	if len(q.jobs) == 0 {
		return nil, nil
	}
	job := q.jobs[0]
	q.jobs = q.jobs[1:]
	q.claimed = append(q.claimed, job.ID)
	copy := *job
	return &copy, nil
}
func (q *fakeQueue) ExtendLease(context.Context, int64, string, time.Duration) error {
	return q.extendErr
}
func (q *fakeQueue) Complete(_ context.Context, id int64, _ string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.completed = append(q.completed, id)
	return nil
}
func (q *fakeQueue) Fail(_ context.Context, id int64, _ string, message string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.failed == nil {
		q.failed = make(map[int64]string)
	}
	q.failed[id] = message
	return nil
}
func (q *fakeQueue) RequireReconciliation(_ context.Context, id int64, _ string, message string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.reconciliation == nil {
		q.reconciliation = make(map[int64]string)
	}
	q.reconciliation[id] = message
	return nil
}

type fakeProcessor struct {
	mu            sync.Mutex
	executions    map[int64]*migrationexecution.Execution
	executeCalls  int
	recoverCalls  int
	activeCalls   int
	maxActive     int
	executeResult *migrationexecution.Execution
	recoverResult *migrationexecution.Execution
	executeErr    error
	recoverErr    error
	started       chan struct{}
	release       chan struct{}
}

func (p *fakeProcessor) ExecuteExisting(ctx context.Context, id int64) (*migrationexecution.Execution, error) {
	p.mu.Lock()
	p.executeCalls++
	p.activeCalls++
	if p.activeCalls > p.maxActive {
		p.maxActive = p.activeCalls
	}
	result, err := p.executeResult, p.executeErr
	started, release := p.started, p.release
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.activeCalls--
		p.mu.Unlock()
	}()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return result, err
}
func (p *fakeProcessor) RecoverExisting(ctx context.Context, id int64) (*migrationexecution.Execution, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.recoverCalls++
	return p.recoverResult, p.recoverErr
}
func (p *fakeProcessor) GetByID(_ context.Context, id int64) (*migrationexecution.Execution, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	result := p.executions[id]
	if result == nil {
		return nil, errors.New("not found")
	}
	copy := *result
	return &copy, nil
}

func testConfig() Config {
	cfg := DefaultConfig("worker-test")
	cfg.PollInterval = 100 * time.Millisecond
	cfg.LeaseDuration = 3 * time.Second
	cfg.HeartbeatInterval = 500 * time.Millisecond
	cfg.ShutdownTimeout = time.Second
	return cfg
}
func newTestWorker(t *testing.T, q *fakeQueue, p *fakeProcessor) *Worker {
	t.Helper()
	w, err := New(q, p, testConfig(), log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	return w
}
func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was not satisfied before timeout")
}

func TestWorkerDispatchesExecuteAndCompletesJob(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 1, ExecutionID: 11, Type: jobqueue.TypeExecute}}}
	p := &fakeProcessor{executeResult: &migrationexecution.Execution{ID: 11, Status: migrationexecution.ExecutionCompleted}}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.completed) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.executeCalls != 1 {
		t.Fatalf("execute calls = %d, want 1", p.executeCalls)
	}
	if len(q.completed) != 1 || q.completed[0] != 1 {
		t.Fatalf("unexpected completed jobs: %v", q.completed)
	}
}

func TestWorkerDispatchesRecoveryJob(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 2, ExecutionID: 22, Type: jobqueue.TypeRecover}}}
	p := &fakeProcessor{recoverResult: &migrationexecution.Execution{ID: 22, Status: migrationexecution.ExecutionCompleted}}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.completed) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if p.recoverCalls != 1 {
		t.Fatalf("recovery calls = %d, want 1", p.recoverCalls)
	}
}

func TestWorkerMarksFailedExecutionAsFailedJob(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 3, ExecutionID: 33, Type: jobqueue.TypeExecute}}}
	p := &fakeProcessor{executeResult: &migrationexecution.Execution{
		ID: 33, Status: migrationexecution.ExecutionFailed, ErrorMessage: "DDL failed",
	}}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return q.failed[3] != "" })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if q.failed[3] != "DDL failed" {
		t.Fatalf("failure message = %q", q.failed[3])
	}
}

func TestWorkerRequiresReconciliationForUncertainOutcome(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 4, ExecutionID: 44, Type: jobqueue.TypeExecute}}}
	p := &fakeProcessor{executeErr: errors.New("metadata update failed")}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool { q.mu.Lock(); defer q.mu.Unlock(); return q.reconciliation[4] != "" })
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if q.reconciliation[4] == "" {
		t.Fatal("expected reconciliation requirement")
	}
}

func TestWorkerStopsProcessingWhenLeaseHeartbeatFails(t *testing.T) {
	q := &fakeQueue{
		jobs:      []*jobqueue.Job{{ID: 5, ExecutionID: 55, Type: jobqueue.TypeExecute}},
		extendErr: jobqueue.ErrLeaseLost,
	}
	p := &fakeProcessor{
		executeResult: &migrationexecution.Execution{ID: 55, Status: migrationexecution.ExecutionCompleted},
		started:       make(chan struct{}, 1),
		release:       make(chan struct{}),
	}
	cfg := testConfig()
	cfg.HeartbeatInterval = 100 * time.Millisecond
	w, err := New(q, p, cfg, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	select {
	case <-p.started:
	case <-time.After(time.Second):
		t.Fatal("processor did not start")
	}
	waitFor(t, func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.executeCalls == 1
	})
	// Heartbeat failure cancels the processing context; processor exits on ctx.
	waitFor(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return len(q.completed) == 0 && len(q.failed) == 0 && len(q.reconciliation) == 0
	})
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not shut down")
	}
	close(p.release)
	if len(q.completed) != 0 {
		t.Fatal("job must not be completed after lease loss")
	}
}

func TestWorkerConfigRejectsUnsafeHeartbeat(t *testing.T) {
	cfg := testConfig()
	cfg.HeartbeatInterval = cfg.LeaseDuration
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig, got %v", err)
	}
}

func TestWorkerConfigRejectsConcurrencyAboveOne(t *testing.T) {
	cfg := testConfig()
	cfg.MaxConcurrentJobs = 2
	if err := cfg.Validate(); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("expected ErrInvalidConfig for concurrency above one, got %v", err)
	}
}

func TestWorkerShutdownWaitsForActiveJob(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 71, ExecutionID: 171, Type: jobqueue.TypeExecute}}}
	p := &fakeProcessor{
		executeResult: &migrationexecution.Execution{ID: 171, Status: migrationexecution.ExecutionCompleted},
		started:       make(chan struct{}, 1),
		release:       make(chan struct{}),
	}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	select {
	case <-p.started:
	case <-time.After(2 * time.Second):
		t.Fatal("processor did not start")
	}
	cancel()

	select {
	case err := <-done:
		t.Fatalf("worker returned before active job was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	close(p.release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not finish graceful shutdown")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.completed) != 1 {
		t.Fatalf("completed jobs = %d, want 1", len(q.completed))
	}
}

func TestWorkerDoesNotPollWhenSingletonLockIsHeld(t *testing.T) {
	q := &fakeQueue{workerLockErr: jobqueue.ErrWorkerAlreadyRunning}
	p := &fakeProcessor{}
	w := newTestWorker(t, q, p)

	err := w.Run(context.Background())
	if !errors.Is(err, jobqueue.ErrWorkerAlreadyRunning) {
		t.Fatalf("expected singleton lock error, got %v", err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.claimed) != 0 {
		t.Fatalf("worker claimed %d jobs without singleton lock", len(q.claimed))
	}
}

func TestWorkerRequiresReconciliationWhenFailedOperationMayHaveAppliedDDL(t *testing.T) {
	q := &fakeQueue{jobs: []*jobqueue.Job{{ID: 31, ExecutionID: 331, Type: jobqueue.TypeExecute}}}
	p := &fakeProcessor{executeResult: &migrationexecution.Execution{
		ID:           331,
		Status:       migrationexecution.ExecutionFailed,
		ErrorMessage: "failed to persist operation completion",
		Operations: []migrationexecution.Operation{{
			OperationID: 1,
			Status:      migrationexecution.OperationFailed,
		}},
	}}
	w := newTestWorker(t, q, p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitFor(t, func() bool {
		q.mu.Lock()
		defer q.mu.Unlock()
		return q.reconciliation[31] != ""
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned error: %v", err)
	}
	if q.reconciliation[31] == "" {
		t.Fatal("expected reconciliation requirement for a failed DDL operation")
	}
	if q.failed[31] != "" {
		t.Fatal("uncertain DDL outcome must not be marked as an ordinary failed job")
	}
}
