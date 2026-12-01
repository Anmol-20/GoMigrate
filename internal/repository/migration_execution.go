package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/go-sql-driver/mysql"

	"github.com/Anmol-20/gomigrate/internal/jobqueue"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
)

// MigrationExecutionRepository defines persistence operations used by the
// execution service. Status updates are conditional to prevent stale workers
// from silently overwriting a newer state.
type MigrationExecutionRepository interface {
	Create(ctx context.Context, execution *migrationexecution.Execution) error
	CreateQueued(ctx context.Context, execution *migrationexecution.Execution) error
	CreateRecovery(ctx context.Context, execution *migrationexecution.Execution) error
	CreateRecoveryQueued(ctx context.Context, execution *migrationexecution.Execution) error
	GetByID(ctx context.Context, id int64) (*migrationexecution.Execution, error)
	TransitionExecution(ctx context.Context, id int64, from, to, message string) error
	TransitionOperation(ctx context.Context, executionID int64, operationID int, from, to, message string) error
}

var ErrExecutionAlreadyActive = migrationexecution.ErrExecutionAlreadyActive

type MySQLMigrationExecutionRepository struct{ db *sql.DB }

func (r *MySQLMigrationExecutionRepository) CreateRecovery(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return r.createRecovery(ctx, execution, false)
}

// CreateRecoveryQueued creates the recovery execution, its operation records,
// and its durable RECOVER job in one metadata transaction.
func (r *MySQLMigrationExecutionRepository) CreateRecoveryQueued(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return r.createRecovery(ctx, execution, true)
}

func (r *MySQLMigrationExecutionRepository) createRecovery(
	ctx context.Context,
	execution *migrationexecution.Execution,
	enqueue bool,
) error {
	if execution == nil || execution.PlanID <= 0 {
		return fmt.Errorf("valid recovery execution and plan ID are required")
	}

	if execution.ExecutionKind != migrationexecution.ExecutionKindRecovery {
		return migrationexecution.ErrInvalidExecutionKind
	}

	if err := migrationexecution.ValidateExecutionKind(
		execution.ExecutionKind,
		execution.RecoveryOfExecutionID,
	); err != nil {
		return err
	}

	sourceExecutionID := *execution.RecoveryOfExecutionID

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create recovery execution: %w", err)
	}
	defer tx.Rollback()

	// Step 1: Lock and load the source execution.
	// This ensures its status and lineage are checked transactionally.
	var source migrationexecution.Execution
	var sourceRecoveryID sql.NullInt64

	err = tx.QueryRowContext(
		ctx,
		`SELECT
            id,
            plan_id,
            status,
            execution_kind,
            recovery_of_execution_id
         FROM migration_executions
         WHERE id = ?
         FOR UPDATE`,
		sourceExecutionID,
	).Scan(
		&source.ID,
		&source.PlanID,
		&source.Status,
		&source.ExecutionKind,
		&sourceRecoveryID,
	)
	if err != nil {
		return fmt.Errorf("load recovery source execution: %w", err)
	}

	if sourceRecoveryID.Valid {
		value := sourceRecoveryID.Int64
		source.RecoveryOfExecutionID = &value
	}

	// Step 2: Validate that the source is a FAILED execution
	// belonging to the same plan.
	if err := migrationexecution.ValidateRecoverySource(
		&source,
		execution.PlanID,
	); err != nil {
		return err
	}

	if source.ID != sourceExecutionID {
		return migrationexecution.ErrRecoveryNotAllowed
	}

	// Step 3: Create a separate RECOVERY execution.
	// The active_plan_id unique index prevents another active
	// execution for this plan.
	result, err := tx.ExecContext(
		ctx,
		`INSERT INTO migration_executions
            (plan_id, execution_kind, recovery_of_execution_id, status)
         VALUES (?, ?, ?, ?)`,
		execution.PlanID,
		migrationexecution.ExecutionKindRecovery,
		sourceExecutionID,
		migrationexecution.ExecutionPending,
	)
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return fmt.Errorf(
				"%w: plan ID %d",
				ErrExecutionAlreadyActive,
				execution.PlanID,
			)
		}

		return fmt.Errorf("insert recovery execution: %w", err)
	}

	executionID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get recovery execution ID: %w", err)
	}

	// Step 4: Load the immutable plan snapshot.
	var planSnapshot struct {
		Operations []struct {
			ID    int    `json:"id"`
			Type  string `json:"type"`
			Table string `json:"table"`
		} `json:"operations"`
	}

	var payload []byte

	if err := tx.QueryRowContext(
		ctx,
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
		execution.PlanID,
	).Scan(&payload); err != nil {
		return fmt.Errorf("load migration plan for recovery: %w", err)
	}

	if err := json.Unmarshal(payload, &planSnapshot); err != nil {
		return fmt.Errorf("decode recovery plan operations: %w", err)
	}

	// Step 5: Create fresh operation records for this recovery.
	for _, op := range planSnapshot.Operations {
		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO migration_execution_operations
                (execution_id, operation_id, operation_type, table_name, status)
             VALUES (?, ?, ?, ?, ?)`,
			executionID,
			op.ID,
			op.Type,
			op.Table,
			migrationexecution.OperationPending,
		)
		if err != nil {
			return fmt.Errorf(
				"insert recovery operation %d: %w",
				op.ID,
				err,
			)
		}
	}

	// Step 6: Optionally enqueue recovery in the same transaction. The
	// synchronous compatibility path intentionally does not create a job.
	if enqueue {
		if _, err := jobqueue.EnqueueTx(
			ctx, tx, executionID, jobqueue.TypeRecover,
		); err != nil {
			return fmt.Errorf("enqueue recovery execution: %w", err)
		}
	}

	// Step 7: Commit the recovery execution, operation records, and optional job.
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit recovery execution: %w", err)
	}

	execution.ID = executionID
	execution.Status = migrationexecution.ExecutionPending
	execution.ExecutionKind = migrationexecution.ExecutionKindRecovery

	return nil
}

func NewMySQLMigrationExecutionRepository(db *sql.DB) *MySQLMigrationExecutionRepository {
	return &MySQLMigrationExecutionRepository{db: db}
}

func (r *MySQLMigrationExecutionRepository) Create(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return r.create(ctx, execution, false)
}

// CreateQueued creates an initial execution and its durable EXECUTE job in
// the same metadata transaction as the plan claim and operation records.
func (r *MySQLMigrationExecutionRepository) CreateQueued(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return r.create(ctx, execution, true)
}

func (r *MySQLMigrationExecutionRepository) create(
	ctx context.Context,
	execution *migrationexecution.Execution,
	enqueue bool,
) error {
	if execution == nil || execution.PlanID <= 0 {
		return fmt.Errorf("valid execution and plan ID are required")
	}

	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin create execution: %w", err)
	}
	defer tx.Rollback()

	if execution.ExecutionKind == "" {
		execution.ExecutionKind = migrationexecution.ExecutionKindInitial
	}

	if err := migrationexecution.ValidateExecutionKind(
		execution.ExecutionKind,
		execution.RecoveryOfExecutionID,
	); err != nil {
		return err
	}

	if execution.ExecutionKind != migrationexecution.ExecutionKindInitial {
		return fmt.Errorf(
			"Create only supports INITIAL executions; recovery creation is not implemented yet",
		)
	}

	// Step 1: Atomically claim the plan.
	// The PRIMARY KEY on plan_id guarantees only one claim per plan.
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO migration_plan_execution_claims (plan_id) VALUES (?)`,
		execution.PlanID,
	)
	if err != nil {
		var mysqlErr *mysql.MySQLError
		if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
			return fmt.Errorf(
				"%w: plan ID %d",
				migrationexecution.ErrPlanAlreadyClaimed,
				execution.PlanID,
			)
		}

		return fmt.Errorf("claim migration plan: %w", err)
	}

	// Step 2: Create the initial execution record.
	result, err := tx.ExecContext(
		ctx,
		`INSERT INTO migration_executions
        (plan_id, execution_kind, recovery_of_execution_id, status)
     VALUES (?, ?, NULL, ?)`,
		execution.PlanID,
		migrationexecution.ExecutionKindInitial,
		migrationexecution.ExecutionPending,
	)
	if err != nil {
		return fmt.Errorf("insert migration execution: %w", err)
	}

	executionID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("get migration execution ID: %w", err)
	}

	// Step 3: Associate the claim with the new execution.
	claimResult, err := tx.ExecContext(
		ctx,
		`UPDATE migration_plan_execution_claims
         SET execution_id = ?
         WHERE plan_id = ? AND execution_id IS NULL`,
		executionID,
		execution.PlanID,
	)
	if err != nil {
		return fmt.Errorf("associate execution with plan claim: %w", err)
	}

	if err := requireOneRow(
		claimResult,
		"plan claim could not be associated with execution",
	); err != nil {
		return err
	}

	// Step 4: Load the immutable plan snapshot.
	var planSnapshot struct {
		Operations []struct {
			ID    int    `json:"id"`
			Type  string `json:"type"`
			Table string `json:"table"`
		} `json:"operations"`
	}

	var payload []byte

	if err := tx.QueryRowContext(
		ctx,
		`SELECT plan_json FROM migration_plans WHERE id = ?`,
		execution.PlanID,
	).Scan(&payload); err != nil {
		return fmt.Errorf("load migration plan: %w", err)
	}

	if err := json.Unmarshal(payload, &planSnapshot); err != nil {
		return fmt.Errorf("decode migration plan operations: %w", err)
	}

	// Step 5: Create operation records.
	for _, op := range planSnapshot.Operations {
		_, err := tx.ExecContext(
			ctx,
			`INSERT INTO migration_execution_operations
            (execution_id, operation_id, operation_type, table_name, status)
         VALUES (?, ?, ?, ?, ?)`,
			executionID,
			op.ID,
			op.Type,
			op.Table,
			migrationexecution.OperationPending,
		)
		if err != nil {
			return fmt.Errorf(
				"insert execution operation %d: %w",
				op.ID,
				err,
			)
		}
	}

	// Step 6: Optionally enqueue the initial execution in this transaction.
	// Keeping this optional preserves the existing synchronous API path.
	if enqueue {
		if _, err := jobqueue.EnqueueTx(
			ctx, tx, executionID, jobqueue.TypeExecute,
		); err != nil {
			return fmt.Errorf("enqueue initial execution: %w", err)
		}
	}

	// Step 7: Commit claim, execution, operation records, and optional job together.
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit create execution: %w", err)
	}

	execution.ID = executionID
	execution.Status = migrationexecution.ExecutionPending
	execution.ExecutionKind = migrationexecution.ExecutionKindInitial
	execution.RecoveryOfExecutionID = nil

	return nil
}

func (r *MySQLMigrationExecutionRepository) GetByID(
	ctx context.Context,
	id int64,
) (*migrationexecution.Execution, error) {
	if id <= 0 {
		return nil, fmt.Errorf("execution ID must be positive")
	}

	var e migrationexecution.Execution
	var errorMessage sql.NullString
	var recoveryOfExecutionID sql.NullInt64

	err := r.db.QueryRowContext(ctx, `
    SELECT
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
    WHERE id = ?
`, id).Scan(
		&e.ID,
		&e.PlanID,
		&e.ExecutionKind,
		&recoveryOfExecutionID,
		&e.Status,
		&e.StartedAt,
		&e.CompletedAt,
		&errorMessage,
		&e.CreatedAt,
		&e.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	if errorMessage.Valid {
		e.ErrorMessage = errorMessage.String
	}

	if recoveryOfExecutionID.Valid {
		value := recoveryOfExecutionID.Int64
		e.RecoveryOfExecutionID = &value
	}

	rows, err := r.db.QueryContext(ctx, `
        SELECT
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
        ORDER BY operation_id
    `, id)
	if err != nil {
		return nil, fmt.Errorf("list execution operations: %w", err)
	}
	defer rows.Close()

	e.Operations = make([]migrationexecution.Operation, 0)

	for rows.Next() {
		var op migrationexecution.Operation
		var operationErrorMessage sql.NullString

		if err := rows.Scan(
			&op.ID,
			&op.ExecutionID,
			&op.OperationID,
			&op.Type,
			&op.Table,
			&op.Status,
			&op.StartedAt,
			&op.CompletedAt,
			&operationErrorMessage,
			&op.CreatedAt,
			&op.UpdatedAt,
		); err != nil {
			return nil, err
		}

		if operationErrorMessage.Valid {
			op.ErrorMessage = operationErrorMessage.String
		}

		e.Operations = append(e.Operations, op)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return &e, nil
}

func (r *MySQLMigrationExecutionRepository) TransitionExecution(
	ctx context.Context,
	id int64,
	from, to, message string,
) error {
	if err := migrationexecution.ValidExecutionTransition(from, to); err != nil {
		return err
	}

	result, err := r.db.ExecContext(
		ctx,
		`UPDATE migration_executions
		SET status = ?,
			error_message = NULLIF(?, ''),
			started_at = CASE WHEN ? = 'RUNNING' THEN CURRENT_TIMESTAMP ELSE started_at END,
			completed_at = CASE WHEN ? IN ('COMPLETED', 'FAILED', 'CANCELLED') THEN CURRENT_TIMESTAMP ELSE completed_at END
		WHERE id = ? AND status = ?`,
		to,
		message,
		to,
		to,
		id,
		from,
	)
	if err != nil {
		return fmt.Errorf("update execution status: %w", err)
	}

	return requireOneRow(result, "execution status changed or execution not found")
}

func (r *MySQLMigrationExecutionRepository) TransitionOperation(ctx context.Context, executionID int64, operationID int, from, to, message string) error {
	if err := migrationexecution.ValidOperationTransition(from, to); err != nil {
		return err
	}
	result, err := r.db.ExecContext(ctx, `UPDATE migration_execution_operations SET status = ?, error_message = NULLIF(?, ''), started_at = CASE WHEN ? = 'RUNNING' THEN CURRENT_TIMESTAMP ELSE started_at END, completed_at = CASE WHEN ? IN ('COMPLETED', 'FAILED', 'SKIPPED') THEN CURRENT_TIMESTAMP ELSE completed_at END WHERE execution_id = ? AND operation_id = ? AND status = ?`, to, message, to, to, executionID, operationID, from)
	if err != nil {
		return fmt.Errorf("update operation status: %w", err)
	}
	return requireOneRow(result, "operation status changed or operation not found")
}

// ListStaleRunning returns RUNNING executions whose updated_at timestamp
// is older than the supplied number of minutes. It is diagnostic-only.
func (r *MySQLMigrationExecutionRepository) ListStaleRunning(
	ctx context.Context,
	olderThanMinutes int,
) ([]migrationexecution.Execution, error) {
	if olderThanMinutes < 1 {
		return nil, fmt.Errorf("older-than threshold must be at least one minute")
	}

	rows, err := r.db.QueryContext(ctx, `
        SELECT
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
        WHERE status = 'RUNNING'
          AND updated_at < DATE_SUB(CURRENT_TIMESTAMP, INTERVAL ? MINUTE)
        ORDER BY updated_at ASC
    `, olderThanMinutes)

	if err != nil {
		return nil, fmt.Errorf("list stale executions: %w", err)
	}
	defer rows.Close()

	result := make([]migrationexecution.Execution, 0)

	for rows.Next() {
		var e migrationexecution.Execution
		var errorMessage sql.NullString
		var recoveryOfExecutionID sql.NullInt64

		if err := rows.Scan(
			&e.ID,
			&e.PlanID,
			&e.ExecutionKind,
			&recoveryOfExecutionID,
			&e.Status,
			&e.StartedAt,
			&e.CompletedAt,
			&errorMessage,
			&e.CreatedAt,
			&e.UpdatedAt,
		); err != nil {
			return nil, err
		}

		if errorMessage.Valid {
			e.ErrorMessage = errorMessage.String
		}

		if recoveryOfExecutionID.Valid {
			value := recoveryOfExecutionID.Int64
			e.RecoveryOfExecutionID = &value
		}

		result = append(result, e)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return result, nil
}

func requireOneRow(result sql.Result, message string) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("%s", message)
	}
	return nil
}
