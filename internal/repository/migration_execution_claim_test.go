package repository

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

func TestCreateRejectsAlreadyClaimedPlan(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)

	mock.ExpectBegin()

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_plan_execution_claims (plan_id) VALUES (?)`,
	)).
		WithArgs(int64(1)).
		WillReturnError(&mysql.MySQLError{
			Number:  1062,
			Message: "Duplicate entry",
		})

	mock.ExpectRollback()

	execution := &migrationexecution.Execution{
		PlanID: 1,
	}

	err = repo.Create(context.Background(), execution)

	if !errors.Is(err, migrationexecution.ErrPlanAlreadyClaimed) {
		t.Fatalf(
			"expected ErrPlanAlreadyClaimed, got %v",
			err,
		)
	}

	if execution.ID != 0 {
		t.Errorf("execution ID = %d, want 0", execution.ID)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestCreateSuccessfullyClaimsPlan(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)

	execution := &migrationexecution.Execution{
		PlanID: 1,
	}

	mock.ExpectBegin()

	// Step 1: Claim the migration plan.
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_plan_execution_claims (plan_id) VALUES (?)`,
	)).
		WithArgs(int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// Step 2: Create the initial migration execution.
	mock.ExpectExec(
		`INSERT INTO migration_executions\s+\(plan_id, execution_kind, recovery_of_execution_id, status\)\s+VALUES \(\?, \?, NULL, \?\)`,
	).
		WithArgs(
			int64(1),
			migrationexecution.ExecutionKindInitial,
			migrationexecution.ExecutionPending,
		).
		WillReturnResult(sqlmock.NewResult(10, 1))

	// Step 3: Associate the execution with the claim.
	mock.ExpectExec(regexp.QuoteMeta(
		`UPDATE migration_plan_execution_claims
        SET execution_id = ?
        WHERE plan_id = ? AND execution_id IS NULL`,
	)).
		WithArgs(int64(10), int64(1)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	// Step 4: Load the persisted migration plan.
	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
	)).
		WithArgs(int64(1)).
		WillReturnRows(
			sqlmock.NewRows([]string{"plan_json"}).
				AddRow(`{
                    "operations": [
                        {
                            "id": 1,
                            "type": "CREATE_TABLE",
                            "table": "customers"
                        }
                    ]
                }`),
		)

	// Step 5: Create the execution operation record.
	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_execution_operations
        (execution_id, operation_id, operation_type, table_name, status)
        VALUES (?, ?, ?, ?, ?)`,
	)).
		WithArgs(
			int64(10),
			1,
			"CREATE_TABLE",
			"customers",
			migrationexecution.OperationPending,
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectCommit()

	err = repo.Create(context.Background(), execution)
	if err != nil {
		t.Fatalf("Create returned error: %v", err)
	}

	if execution.ID != 10 {
		t.Errorf("execution ID = %d, want 10", execution.ID)
	}

	if execution.Status != migrationexecution.ExecutionPending {
		t.Errorf(
			"execution status = %q, want %q",
			execution.Status,
			migrationexecution.ExecutionPending,
		)
	}

	if execution.ExecutionKind != migrationexecution.ExecutionKindInitial {
		t.Errorf(
			"execution kind = %q, want %q",
			execution.ExecutionKind,
			migrationexecution.ExecutionKindInitial,
		)
	}

	if execution.RecoveryOfExecutionID != nil {
		t.Errorf(
			"recovery source ID = %v, want nil",
			execution.RecoveryOfExecutionID,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}
