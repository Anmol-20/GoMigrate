package repository

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
)

func TestCreateRecoveryRejectsActiveExecutionConflict(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)

	sourceExecutionID := int64(7)

	execution := &migrationexecution.Execution{
		PlanID:                2,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &sourceExecutionID,
	}

	mock.ExpectBegin()

	sourceQuery := regexp.QuoteMeta(
		`SELECT
            id,
            plan_id,
            status,
            execution_kind,
            recovery_of_execution_id
         FROM migration_executions
         WHERE id = ?
         FOR UPDATE`,
	)

	mock.ExpectQuery(sourceQuery).
		WithArgs(sourceExecutionID).
		WillReturnRows(
			sqlmock.NewRows([]string{
				"id",
				"plan_id",
				"status",
				"execution_kind",
				"recovery_of_execution_id",
			}).AddRow(
				int64(7),
				int64(2),
				migrationexecution.ExecutionFailed,
				migrationexecution.ExecutionKindInitial,
				nil,
			),
		)

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_executions
            (plan_id, execution_kind, recovery_of_execution_id, status)
         VALUES (?, ?, ?, ?)`,
	)).
		WithArgs(
			int64(2),
			migrationexecution.ExecutionKindRecovery,
			sourceExecutionID,
			migrationexecution.ExecutionPending,
		).
		WillReturnError(&mysql.MySQLError{
			Number:  1062,
			Message: "Duplicate entry",
		})

	err = repo.CreateRecovery(context.Background(), execution)
	if !errors.Is(err, ErrExecutionAlreadyActive) {
		t.Fatalf(
			"error = %v, want ErrExecutionAlreadyActive",
			err,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestCreateRecoveryRejectsNonFailedSource(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)

	sourceExecutionID := int64(7)

	execution := &migrationexecution.Execution{
		PlanID:                2,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &sourceExecutionID,
	}

	mock.ExpectBegin()

	sourceQuery := regexp.QuoteMeta(
		`SELECT
            id,
            plan_id,
            status,
            execution_kind,
            recovery_of_execution_id
         FROM migration_executions
         WHERE id = ?
         FOR UPDATE`,
	)

	mock.ExpectQuery(sourceQuery).
		WithArgs(sourceExecutionID).
		WillReturnRows(
			sqlmock.NewRows([]string{
				"id",
				"plan_id",
				"status",
				"execution_kind",
				"recovery_of_execution_id",
			}).AddRow(
				int64(7),
				int64(2),
				migrationexecution.ExecutionCompleted,
				migrationexecution.ExecutionKindInitial,
				nil,
			),
		)

	err = repo.CreateRecovery(context.Background(), execution)
	if !errors.Is(err, migrationexecution.ErrRecoveryNotAllowed) {
		t.Fatalf(
			"error = %v, want ErrRecoveryNotAllowed",
			err,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestCreateRecoverySuccessfullyCreatesLinkedExecution(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	repo := NewMySQLMigrationExecutionRepository(db)

	sourceExecutionID := int64(7)

	execution := &migrationexecution.Execution{
		PlanID:                2,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &sourceExecutionID,
	}

	mock.ExpectBegin()

	sourceQuery := regexp.QuoteMeta(
		`SELECT
            id,
            plan_id,
            status,
            execution_kind,
            recovery_of_execution_id
         FROM migration_executions
         WHERE id = ?
         FOR UPDATE`,
	)

	mock.ExpectQuery(sourceQuery).
		WithArgs(sourceExecutionID).
		WillReturnRows(
			sqlmock.NewRows([]string{
				"id",
				"plan_id",
				"status",
				"execution_kind",
				"recovery_of_execution_id",
			}).AddRow(
				int64(7),
				int64(2),
				migrationexecution.ExecutionFailed,
				migrationexecution.ExecutionKindInitial,
				nil,
			),
		)

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_executions
            (plan_id, execution_kind, recovery_of_execution_id, status)
         VALUES (?, ?, ?, ?)`,
	)).
		WithArgs(
			int64(2),
			migrationexecution.ExecutionKindRecovery,
			sourceExecutionID,
			migrationexecution.ExecutionPending,
		).
		WillReturnResult(sqlmock.NewResult(8, 1))

	planJSON := `{
        "operations": [
            {
                "id": 1,
                "type": "CREATE_TABLE",
                "table": "customers"
            },
            {
                "id": 2,
                "type": "ADD_INDEX",
                "table": "customers"
            }
        ]
    }`

	mock.ExpectQuery(regexp.QuoteMeta(
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
	)).
		WithArgs(int64(2)).
		WillReturnRows(
			sqlmock.NewRows([]string{"plan_json"}).
				AddRow(planJSON),
		)

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_execution_operations
                (execution_id, operation_id, operation_type, table_name, status)
             VALUES (?, ?, ?, ?, ?)`,
	)).
		WithArgs(
			int64(8),
			1,
			"CREATE_TABLE",
			"customers",
			migrationexecution.OperationPending,
		).
		WillReturnResult(sqlmock.NewResult(1, 1))

	mock.ExpectExec(regexp.QuoteMeta(
		`INSERT INTO migration_execution_operations
                (execution_id, operation_id, operation_type, table_name, status)
             VALUES (?, ?, ?, ?, ?)`,
	)).
		WithArgs(
			int64(8),
			2,
			"ADD_INDEX",
			"customers",
			migrationexecution.OperationPending,
		).
		WillReturnResult(sqlmock.NewResult(2, 1))

	mock.ExpectCommit()

	err = repo.CreateRecovery(context.Background(), execution)
	if err != nil {
		t.Fatalf("CreateRecovery returned error: %v", err)
	}

	if execution.ID != 8 {
		t.Errorf("execution ID = %d, want 8", execution.ID)
	}

	if execution.Status != migrationexecution.ExecutionPending {
		t.Errorf(
			"execution status = %q, want %q",
			execution.Status,
			migrationexecution.ExecutionPending,
		)
	}

	if execution.ExecutionKind != migrationexecution.ExecutionKindRecovery {
		t.Errorf(
			"execution kind = %q, want %q",
			execution.ExecutionKind,
			migrationexecution.ExecutionKindRecovery,
		)
	}

	if execution.RecoveryOfExecutionID == nil ||
		*execution.RecoveryOfExecutionID != sourceExecutionID {
		t.Errorf(
			"recovery source ID = %v, want %d",
			execution.RecoveryOfExecutionID,
			sourceExecutionID,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled SQL expectations: %v", err)
	}
}

func TestGetByIDHandlesNullableErrorMessages(t *testing.T) {
	tests := []struct {
		name              string
		executionError    any
		operationError    any
		expectedExecError string
		expectedOpError   string
	}{
		{
			name:           "successful execution with NULL errors",
			executionError: nil,
			operationError: nil,
		},
		{
			name:              "failed execution with populated errors",
			executionError:    "execution failed",
			operationError:    "operation failed",
			expectedExecError: "execution failed",
			expectedOpError:   "operation failed",
		},
	}

	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("create sqlmock: %v", err)
			}
			defer db.Close()

			repo := NewMySQLMigrationExecutionRepository(db)

			executionQuery := regexp.QuoteMeta(
				`SELECT
        id,
        plan_id,
        execution_kind,
        recovery_of_execution_id,
        status,
        started_at,
        completed_at,
        error_message,
        created_at,
        updated_at
    FROM migration_executions
    WHERE id = ?`,
			)

			mock.ExpectQuery(executionQuery).
				WithArgs(int64(1)).
				WillReturnRows(
					sqlmock.NewRows([]string{
						"id",
						"plan_id",
						"execution_kind",
						"recovery_of_execution_id",
						"status",
						"started_at",
						"completed_at",
						"error_message",
						"created_at",
						"updated_at",
					}).AddRow(
						int64(1),
						int64(1),
						migrationexecution.ExecutionKindInitial,
						nil,
						"COMPLETED",
						now,
						now,
						tt.executionError,
						now,
						now,
					),
				)

			operationQuery := regexp.QuoteMeta(
				`SELECT
            id,
            execution_id,
            operation_id,
            operation_type,
            table_name,
            status,
            started_at,
            completed_at,
            error_message,
            created_at,
            updated_at
        FROM migration_execution_operations
        WHERE execution_id = ?
        ORDER BY operation_id`,
			)

			mock.ExpectQuery(operationQuery).
				WithArgs(int64(1)).
				WillReturnRows(
					sqlmock.NewRows([]string{
						"id",
						"execution_id",
						"operation_id",
						"operation_type",
						"table_name",
						"status",
						"started_at",
						"completed_at",
						"error_message",
						"created_at",
						"updated_at",
					}).AddRow(
						int64(1),
						int64(1),
						1,
						"CREATE_TABLE",
						"customers",
						"COMPLETED",
						now,
						now,
						tt.operationError,
						now,
						now,
					),
				)

			execution, err := repo.GetByID(context.Background(), 1)
			if err != nil {
				t.Fatalf("GetByID returned error: %v", err)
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

			if execution.ErrorMessage != tt.expectedExecError {
				t.Errorf(
					"execution error = %q, want %q",
					execution.ErrorMessage,
					tt.expectedExecError,
				)
			}

			if len(execution.Operations) != 1 {
				t.Fatalf(
					"got %d operations, want 1",
					len(execution.Operations),
				)
			}

			if execution.Operations[0].ErrorMessage != tt.expectedOpError {
				t.Errorf(
					"operation error = %q, want %q",
					execution.Operations[0].ErrorMessage,
					tt.expectedOpError,
				)
			}

			if err := mock.ExpectationsWereMet(); err != nil {
				t.Errorf("unfulfilled SQL expectations: %v", err)
			}
		})
	}
}
