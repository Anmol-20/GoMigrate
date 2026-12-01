package jobqueue

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// MySQLRepository persists jobs in the GoMigrate metadata database.
type MySQLRepository struct {
	db *sql.DB
}

func NewMySQLRepository(db *sql.DB) *MySQLRepository {
	return &MySQLRepository{db: db}
}

// AcquireWorkerLock ensures only one worker process consumes the queue while
// the execution engine uses a single shared validation database/advisory lock.
// The returned release function is safe to call more than once.
func (r *MySQLRepository) AcquireWorkerLock(
	ctx context.Context,
	workerID string,
) (func(), error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("%w: repository database is nil", ErrInvalidJob)
	}
	if strings.TrimSpace(workerID) == "" || len(workerID) > 128 {
		return nil, fmt.Errorf("%w: worker ID must contain 1 to 128 characters", ErrInvalidJob)
	}

	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open worker lock connection: %w", err)
	}

	const lockName = "gomigrate:background-worker:singleton"
	var acquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", lockName).Scan(&acquired); err != nil {
		discardSQLConnection(conn)
		return nil, fmt.Errorf("acquire singleton worker lock: %w", err)
	}
	if !acquired.Valid || acquired.Int64 != 1 {
		_ = conn.Close()
		return nil, ErrWorkerAlreadyRunning
	}

	var once sync.Once
	release := func() {
		once.Do(func() {
			var released sql.NullInt64
			releaseCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := conn.QueryRowContext(
				releaseCtx,
				"SELECT RELEASE_LOCK(?)",
				lockName,
			).Scan(&released)
			cancel()
			if err != nil {
				// Never return a connection to the pool if its session-level
				// advisory lock may still be held.
				discardSQLConnection(conn)
				return
			}
			_ = conn.Close()
		})
	}
	return release, nil
}

func discardSQLConnection(conn *sql.Conn) {
	if conn == nil {
		return
	}
	_ = conn.Raw(func(any) error {
		return driver.ErrBadConn
	})
	_ = conn.Close()
}

// EnqueueTx inserts a job using the caller's transaction. Execution creation
// must call this before committing, so an execution can never be committed
// without its corresponding durable job (or vice versa).
func EnqueueTx(
	ctx context.Context,
	tx *sql.Tx,
	executionID int64,
	jobType string,
) (int64, error) {
	if tx == nil || executionID <= 0 {
		return 0, fmt.Errorf("%w: transaction and positive execution ID are required", ErrInvalidJob)
	}
	if err := ValidateJobType(jobType); err != nil {
		return 0, err
	}

	result, err := tx.ExecContext(
		ctx,
		`INSERT INTO migration_jobs (execution_id, job_type, status)
         VALUES (?, ?, ?)`,
		executionID,
		jobType,
		StatusPending,
	)
	if err != nil {
		return 0, fmt.Errorf("insert migration job: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("get migration job ID: %w", err)
	}
	return id, nil
}

// ClaimNext atomically leases the oldest available job. Expired processing
// jobs are moved to RECONCILIATION_REQUIRED, never back to PENDING: a worker
// may have completed MySQL DDL before crashing, so automatic replay is unsafe.
func (r *MySQLRepository) ClaimNext(
	ctx context.Context,
	workerID string,
	lease time.Duration,
) (*Job, error) {
	if r == nil || r.db == nil {
		return nil, fmt.Errorf("%w: repository database is nil", ErrInvalidJob)
	}
	if err := ValidateWorkerLease(workerID, lease); err != nil {
		return nil, err
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin claim migration job: %w", err)
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(
		ctx,
		`UPDATE migration_jobs
         SET status = ?,
             locked_by = NULL,
             locked_until = NULL,
             last_error = COALESCE(
                 last_error,
                 'Worker lease expired; schema reconciliation is required before any further action'
             ),
             updated_at = UTC_TIMESTAMP()
         WHERE status = ?
           AND locked_until IS NOT NULL
           AND locked_until <= UTC_TIMESTAMP()`,
		StatusReconciliationRequired,
		StatusProcessing,
	)
	if err != nil {
		return nil, fmt.Errorf("expire abandoned migration job leases: %w", err)
	}

	job := &Job{}
	var lockedBy, lastError sql.NullString
	var lockedUntil sql.NullTime

	err = tx.QueryRowContext(
		ctx,
		`SELECT
             id, execution_id, job_type, status, attempts, available_at,
             locked_by, locked_until, last_error, created_at, updated_at
         FROM migration_jobs
         WHERE status = ?
           AND available_at <= UTC_TIMESTAMP()
           AND NOT EXISTS (
               SELECT 1
               FROM migration_jobs AS blocking_job
               WHERE blocking_job.status IN ('PROCESSING', 'RECONCILIATION_REQUIRED')
           )
         ORDER BY id
         LIMIT 1
         FOR UPDATE SKIP LOCKED`,
		StatusPending,
	).Scan(
		&job.ID,
		&job.ExecutionID,
		&job.Type,
		&job.Status,
		&job.Attempts,
		&job.AvailableAt,
		&lockedBy,
		&lockedUntil,
		&lastError,
		&job.CreatedAt,
		&job.UpdatedAt,
	)

	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("commit empty migration job claim: %w", err)
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("select pending migration job: %w", err)
	}

	leaseSeconds := int64(lease / time.Second)
	result, err := tx.ExecContext(
		ctx,
		`UPDATE migration_jobs
         SET status = ?,
             attempts = attempts + 1,
             locked_by = ?,
             locked_until = DATE_ADD(UTC_TIMESTAMP(), INTERVAL ? SECOND),
             started_at = COALESCE(started_at, UTC_TIMESTAMP()),
             updated_at = UTC_TIMESTAMP()
         WHERE id = ? AND status = ?`,
		StatusProcessing,
		strings.TrimSpace(workerID),
		leaseSeconds,
		job.ID,
		StatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("lease migration job: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("check migration job lease update: %w", err)
	}
	if rows != 1 {
		return nil, ErrLeaseLost
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit migration job claim: %w", err)
	}

	now := time.Now().UTC()
	until := now.Add(time.Duration(leaseSeconds) * time.Second)
	job.Status = StatusProcessing
	job.Attempts++
	job.LockedBy = strings.TrimSpace(workerID)
	job.LockedUntil = &until
	job.UpdatedAt = now
	return job, nil
}

// ExtendLease renews a processing job's lease. Workers should heartbeat while
// executing long-running migrations; a worker that has lost its lease must
// stop and leave the execution for reconciliation.
func (r *MySQLRepository) ExtendLease(
	ctx context.Context,
	jobID int64,
	workerID string,
	lease time.Duration,
) error {
	if r == nil || r.db == nil || jobID <= 0 {
		return fmt.Errorf("%w: repository and positive job ID are required", ErrInvalidJob)
	}
	if err := ValidateWorkerLease(workerID, lease); err != nil {
		return err
	}

	result, err := r.db.ExecContext(
		ctx,
		`UPDATE migration_jobs
         SET locked_until = DATE_ADD(UTC_TIMESTAMP(), INTERVAL ? SECOND),
             updated_at = UTC_TIMESTAMP()
         WHERE id = ?
           AND status = ?
           AND locked_by = ?
           AND locked_until > UTC_TIMESTAMP()`,
		int64(lease/time.Second),
		jobID,
		StatusProcessing,
		strings.TrimSpace(workerID),
	)
	if err != nil {
		return fmt.Errorf("extend migration job lease: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check migration job lease extension: %w", err)
	}
	if rows != 1 {
		return ErrLeaseLost
	}
	return nil
}

// Complete marks a job complete only while the caller still owns its lease.
func (r *MySQLRepository) Complete(
	ctx context.Context,
	jobID int64,
	workerID string,
) error {
	return r.finish(ctx, jobID, workerID, StatusCompleted, "")
}

// Fail marks a job terminally failed. Jobs are intentionally not retried
// automatically because a failed worker may have partially applied DDL.
func (r *MySQLRepository) Fail(
	ctx context.Context,
	jobID int64,
	workerID string,
	message string,
) error {
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("%w: failure message is required", ErrInvalidJob)
	}
	return r.finish(ctx, jobID, workerID, StatusFailed, message)
}

// RequireReconciliation releases a job only while the caller still owns a
// non-expired lease. It is used when execution outcome is uncertain and replay
// could repeat partially committed MySQL DDL.
func (r *MySQLRepository) RequireReconciliation(
	ctx context.Context,
	jobID int64,
	workerID string,
	message string,
) error {
	if r == nil || r.db == nil || jobID <= 0 || strings.TrimSpace(workerID) == "" {
		return fmt.Errorf("%w: repository, positive job ID, and worker ID are required", ErrInvalidJob)
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("%w: reconciliation message is required", ErrInvalidJob)
	}

	result, err := r.db.ExecContext(
		ctx,
		`UPDATE migration_jobs
         SET status = ?,
             last_error = ?,
             locked_by = NULL,
             locked_until = NULL,
             updated_at = UTC_TIMESTAMP()
         WHERE id = ?
           AND status = ?
           AND locked_by = ?
           AND locked_until > UTC_TIMESTAMP()`,
		StatusReconciliationRequired,
		message,
		jobID,
		StatusProcessing,
		strings.TrimSpace(workerID),
	)
	if err != nil {
		return fmt.Errorf("mark migration job for reconciliation: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check migration job reconciliation update: %w", err)
	}
	if rows != 1 {
		return ErrLeaseLost
	}
	return nil
}

func (r *MySQLRepository) finish(
	ctx context.Context,
	jobID int64,
	workerID string,
	status string,
	message string,
) error {
	if r == nil || r.db == nil || jobID <= 0 || strings.TrimSpace(workerID) == "" {
		return fmt.Errorf("%w: repository, positive job ID, and worker ID are required", ErrInvalidJob)
	}
	if status != StatusCompleted && status != StatusFailed {
		return fmt.Errorf("%w: invalid terminal job status %q", ErrInvalidJob, status)
	}

	result, err := r.db.ExecContext(
		ctx,
		`UPDATE migration_jobs
         SET status = ?,
             last_error = NULLIF(?, ''),
             locked_by = NULL,
             locked_until = NULL,
             completed_at = UTC_TIMESTAMP(),
             updated_at = UTC_TIMESTAMP()
         WHERE id = ?
           AND status = ?
           AND locked_by = ?
           AND locked_until > UTC_TIMESTAMP()`,
		status,
		message,
		jobID,
		StatusProcessing,
		strings.TrimSpace(workerID),
	)
	if err != nil {
		return fmt.Errorf("finish migration job: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check migration job completion: %w", err)
	}
	if rows != 1 {
		return ErrLeaseLost
	}
	return nil
}
