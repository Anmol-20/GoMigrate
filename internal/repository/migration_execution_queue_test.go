package repository

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/jobqueue"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

func TestCreateQueuedAtomicallyPersistsExecutionOperationsAndJob(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)
	execution := &migrationexecution.Execution{PlanID: 12}

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_plan_execution_claims (plan_id) VALUES (?)`,
	)).WithArgs(int64(12)).WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectExec(
		`INSERT INTO migration_executions\s+\(plan_id, execution_kind, recovery_of_execution_id, status\)\s+VALUES \(\?, \?, NULL, \?\)`,
	).WithArgs(
		int64(12),
		migrationexecution.ExecutionKindInitial,
		migrationexecution.ExecutionPending,
	).WillReturnResult(sqlmock.NewResult(41, 1))

	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE migration_plan_execution_claims
         SET execution_id = ?
         WHERE plan_id = ? AND execution_id IS NULL`,
	)).WithArgs(int64(41), int64(12)).WillReturnResult(sqlmock.NewResult(0, 1))

	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
	)).WithArgs(int64(12)).WillReturnRows(sqlmock.NewRows([]string{"plan_json"}).AddRow(
		`{"operations":[{"id":1,"type":"CREATE_TABLE","table":"queued_customers"}]}`,
	))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_execution_operations
            (execution_id, operation_id, operation_type, table_name, status)
         VALUES (?, ?, ?, ?, ?)`,
	)).WithArgs(
		int64(41), 1, "CREATE_TABLE", "queued_customers",
		migrationexecution.OperationPending,
	).WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_jobs (execution_id, job_type, status)
         VALUES (?, ?, ?)`,
	)).WithArgs(
		int64(41), jobqueue.TypeExecute, jobqueue.StatusPending,
	).WillReturnResult(sqlmock.NewResult(91, 1))

	mock.ExpectCommit()

	if err := repo.CreateQueued(context.Background(), execution); err != nil {
		t.Fatalf("CreateQueued returned error: %v", err)
	}
	if execution.ID != 41 || execution.Status != migrationexecution.ExecutionPending {
		t.Fatalf("unexpected execution after enqueue: %+v", execution)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestCreateQueuedRollsBackWhenJobInsertFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)
	execution := &migrationexecution.Execution{PlanID: 12}

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_plan_execution_claims (plan_id) VALUES (?)`,
	)).WithArgs(int64(12)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(
		`INSERT INTO migration_executions\s+\(plan_id, execution_kind, recovery_of_execution_id, status\)\s+VALUES \(\?, \?, NULL, \?\)`,
	).WithArgs(
		int64(12), migrationexecution.ExecutionKindInitial,
		migrationexecution.ExecutionPending,
	).WillReturnResult(sqlmock.NewResult(42, 1))
	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE migration_plan_execution_claims
         SET execution_id = ?
         WHERE plan_id = ? AND execution_id IS NULL`,
	)).WithArgs(int64(42), int64(12)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
	)).WithArgs(int64(12)).WillReturnRows(sqlmock.NewRows([]string{"plan_json"}).AddRow(
		`{"operations":[]}`,
	))
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_jobs (execution_id, job_type, status)
         VALUES (?, ?, ?)`,
	)).WithArgs(
		int64(42), jobqueue.TypeExecute, jobqueue.StatusPending,
	).WillReturnError(errors.New("simulated queue insert failure"))
	mock.ExpectRollback()

	err = repo.CreateQueued(context.Background(), execution)
	if err == nil {
		t.Fatal("expected queue insert failure")
	}
	if execution.ID != 0 {
		t.Fatalf("execution ID = %d, want 0 after rollback", execution.ID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestCreateRecoveryQueuedAtomicallyPersistsJob(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)
	sourceID := int64(7)
	execution := &migrationexecution.Execution{
		PlanID:                2,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &sourceID,
	}

	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT
            id,
            plan_id,
            status,
            execution_kind,
            recovery_of_execution_id
         FROM migration_executions
         WHERE id = ?
         FOR UPDATE`,
	)).WithArgs(sourceID).WillReturnRows(sqlmock.NewRows([]string{
		"id", "plan_id", "status", "execution_kind", "recovery_of_execution_id",
	}).AddRow(
		int64(7), int64(2), migrationexecution.ExecutionFailed,
		migrationexecution.ExecutionKindInitial, nil,
	))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_executions
            (plan_id, execution_kind, recovery_of_execution_id, status)
         VALUES (?, ?, ?, ?)`,
	)).WithArgs(
		int64(2), migrationexecution.ExecutionKindRecovery,
		sourceID, migrationexecution.ExecutionPending,
	).WillReturnResult(sqlmock.NewResult(8, 1))

	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
	)).WithArgs(int64(2)).WillReturnRows(sqlmock.NewRows([]string{"plan_json"}).AddRow(
		`{"operations":[{"id":1,"type":"CREATE_TABLE","table":"recovery_customers"}]}`,
	))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_execution_operations
                (execution_id, operation_id, operation_type, table_name, status)
             VALUES (?, ?, ?, ?, ?)`,
	)).WithArgs(
		int64(8), 1, "CREATE_TABLE", "recovery_customers",
		migrationexecution.OperationPending,
	).WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_jobs (execution_id, job_type, status)
         VALUES (?, ?, ?)`,
	)).WithArgs(
		int64(8), jobqueue.TypeRecover, jobqueue.StatusPending,
	).WillReturnResult(sqlmock.NewResult(92, 1))

	mock.ExpectCommit()

	if err := repo.CreateRecoveryQueued(context.Background(), execution); err != nil {
		t.Fatalf("CreateRecoveryQueued returned error: %v", err)
	}
	if execution.ID != 8 || execution.Status != migrationexecution.ExecutionPending {
		t.Fatalf("unexpected recovery execution after enqueue: %+v", execution)
	}
	if execution.RecoveryOfExecutionID == nil || *execution.RecoveryOfExecutionID != sourceID {
		t.Fatalf("recovery lineage not preserved: %+v", execution.RecoveryOfExecutionID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}
