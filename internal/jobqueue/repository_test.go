package jobqueue

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestEnqueueTx(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_jobs (execution_id, job_type, status)
         VALUES (?, ?, ?)`,
	)).
		WithArgs(int64(42), TypeExecute, StatusPending).
		WillReturnResult(sqlmock.NewResult(17, 1))

	id, err := EnqueueTx(context.Background(), tx, 42, TypeExecute)
	if err != nil {
		t.Fatalf("EnqueueTx returned error: %v", err)
	}
	if id != 17 {
		t.Fatalf("expected job ID 17, got %d", id)
	}
	mock.ExpectRollback()
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnqueueTxRejectsInvalidInput(t *testing.T) {
	if _, err := EnqueueTx(context.Background(), nil, 1, TypeExecute); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("expected ErrInvalidJob for nil transaction, got %v", err)
	}
	if err := ValidateJobType("UNKNOWN"); !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("expected ErrInvalidJob for unknown job type, got %v", err)
	}
}

func TestClaimNextLeasesOldestPendingJob(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC().Truncate(time.Second)
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusReconciliationRequired, StatusProcessing).
		WillReturnResult(sqlmock.NewResult(0, 0))

	mock.ExpectQuery(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusPending).
		WillReturnRows(sqlmock.NewRows([]string{
			"id", "execution_id", "job_type", "status", "attempts", "available_at",
			"locked_by", "locked_until", "last_error", "created_at", "updated_at",
		}).AddRow(8, 42, TypeRecover, StatusPending, 0, now, nil, nil, nil, now, now))

	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE migration_jobs
         SET status = ?,
             attempts = attempts + 1,
             locked_by = ?,
             locked_until = DATE_ADD(UTC_TIMESTAMP(), INTERVAL ? SECOND),
             started_at = COALESCE(started_at, UTC_TIMESTAMP()),
             updated_at = UTC_TIMESTAMP()
         WHERE id = ? AND status = ?`,
	)).
		WithArgs(StatusProcessing, "worker-a", int64(30), int64(8), StatusPending).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	repo := NewMySQLRepository(db)
	job, err := repo.ClaimNext(context.Background(), "worker-a", 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimNext returned error: %v", err)
	}
	if job == nil {
		t.Fatal("expected a claimed job")
	}
	if job.ID != 8 || job.ExecutionID != 42 || job.Type != TypeRecover {
		t.Fatalf("unexpected claimed job: %+v", job)
	}
	if job.Status != StatusProcessing || job.Attempts != 1 || job.LockedBy != "worker-a" {
		t.Fatalf("job was not marked as leased: %+v", job)
	}
	if job.LockedUntil == nil {
		t.Fatal("expected lease expiry")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestClaimNextReturnsNilWhenQueueIsEmpty(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusReconciliationRequired, StatusProcessing).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusPending).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectCommit()

	repo := NewMySQLRepository(db)
	job, err := repo.ClaimNext(context.Background(), "worker-a", 30*time.Second)
	if err != nil {
		t.Fatalf("ClaimNext returned error: %v", err)
	}
	if job != nil {
		t.Fatalf("expected nil job for empty queue, got %+v", job)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCompleteRequiresCurrentLeaseOwner(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusCompleted, "", int64(8), StatusProcessing, "worker-a").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = NewMySQLRepository(db).Complete(context.Background(), 8, "worker-a")
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestFailStoresTerminalError(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusFailed, "DDL failed", int64(9), StatusProcessing, "worker-b").
		WillReturnResult(sqlmock.NewResult(0, 1))

	if err := NewMySQLRepository(db).Fail(context.Background(), 9, "worker-b", "DDL failed"); err != nil {
		t.Fatalf("Fail returned error: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestExtendLeaseRequiresCurrentLeaseOwner(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE migration_jobs
         SET locked_until = DATE_ADD(UTC_TIMESTAMP(), INTERVAL ? SECOND),
             updated_at = UTC_TIMESTAMP()
         WHERE id = ?
           AND status = ?
           AND locked_by = ?
           AND locked_until > UTC_TIMESTAMP()`,
	)).
		WithArgs(int64(60), int64(8), StatusProcessing, "worker-a").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = NewMySQLRepository(db).ExtendLease(context.Background(), 8, "worker-a", time.Minute)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRequireReconciliationRequiresCurrentLeaseOwner(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectExec(regexp.QuoteMeta(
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
	)).
		WithArgs(StatusReconciliationRequired, "uncertain DDL outcome", int64(12), StatusProcessing, "worker-c").
		WillReturnResult(sqlmock.NewResult(0, 0))

	err = NewMySQLRepository(db).RequireReconciliation(
		context.Background(), 12, "worker-c", "uncertain DDL outcome",
	)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("expected ErrLeaseLost, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRequireReconciliationRejectsEmptyMessage(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	err = NewMySQLRepository(db).RequireReconciliation(
		context.Background(), 12, "worker-c", " ",
	)
	if !errors.Is(err, ErrInvalidJob) {
		t.Fatalf("expected ErrInvalidJob, got %v", err)
	}
}

func TestAcquireWorkerLockAndRelease(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs("gomigrate:background-worker:singleton").
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs("gomigrate:background-worker:singleton").
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	release, err := NewMySQLRepository(db).AcquireWorkerLock(context.Background(), "worker-test")
	if err != nil {
		t.Fatalf("AcquireWorkerLock returned error: %v", err)
	}
	if release == nil {
		t.Fatal("expected release function")
	}
	release()
	release() // The release function must be idempotent.

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAcquireWorkerLockRejectsAnotherWorker(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs("gomigrate:background-worker:singleton").
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(0))

	release, err := NewMySQLRepository(db).AcquireWorkerLock(context.Background(), "worker-test")
	if !errors.Is(err, ErrWorkerAlreadyRunning) {
		t.Fatalf("expected ErrWorkerAlreadyRunning, got %v", err)
	}
	if release != nil {
		t.Fatal("release function must be nil when lock acquisition fails")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
