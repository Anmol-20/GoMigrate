package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/Anmol-20/gomigrate/internal/mysqlclient"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
)

var ErrQueueUnavailable = errors.New("durable migration queue is unavailable")

type ExecutionPlanRepository interface {
	GetByID(ctx context.Context, id int64) (*migrationplan.Plan, error)
}

type ExecutionRepository interface {
	Create(ctx context.Context, execution *migrationexecution.Execution) error
	CreateRecovery(ctx context.Context, execution *migrationexecution.Execution) error
	GetByID(ctx context.Context, id int64) (*migrationexecution.Execution, error)
	TransitionExecution(ctx context.Context, id int64, from, to, message string) error
	TransitionOperation(ctx context.Context, executionID int64, operationID int, from, to, message string) error
	ListStaleRunning(ctx context.Context, olderThanMinutes int) ([]migrationexecution.Execution, error)
}

// QueuedExecutionRepository is implemented by repositories that can atomically
// persist an execution, its operation rows, and its durable queue job.
type QueuedExecutionRepository interface {
	CreateQueued(ctx context.Context, execution *migrationexecution.Execution) error
}

// QueuedRecoveryRepository provides the equivalent atomic path for recovery.
type QueuedRecoveryRepository interface {
	CreateRecoveryQueued(ctx context.Context, execution *migrationexecution.Execution) error
}

type ValidationDatabaseProvider interface {
	OpenValidationDatabase(ctx context.Context, targetConnectionID int64) (*sql.DB, error)
}

type MigrationExecutionService struct {
	plans      ExecutionPlanRepository
	executions ExecutionRepository
	databases  ValidationDatabaseProvider
}

func NewMigrationExecutionService(plans ExecutionPlanRepository, executions ExecutionRepository, databases ValidationDatabaseProvider) *MigrationExecutionService {
	return &MigrationExecutionService{plans: plans, executions: executions, databases: databases}
}

// QueueExecution validates a persisted plan and atomically creates a PENDING
// execution plus its EXECUTE job. It returns without running migration SQL.
func (s *MigrationExecutionService) QueueExecution(
	ctx context.Context,
	planID int64,
) (*migrationexecution.Execution, error) {
	if planID <= 0 {
		return nil, fmt.Errorf("%w: invalid migration plan ID", ErrInvalidInput)
	}

	plan, err := s.plans.GetByID(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("load migration plan: %w", err)
	}
	if plan == nil {
		return nil, fmt.Errorf("migration plan not found: %w", sql.ErrNoRows)
	}
	if plan.ID != planID {
		return nil, fmt.Errorf("loaded migration plan ID %d does not match requested ID %d", plan.ID, planID)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate migration plan: %w", err)
	}
	if plan.TargetConnectionID <= 0 {
		return nil, fmt.Errorf("migration plan has no target connection")
	}

	queuedRepo, ok := s.executions.(QueuedExecutionRepository)
	if !ok {
		return nil, ErrQueueUnavailable
	}

	execution := &migrationexecution.Execution{
		PlanID:        plan.ID,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	if err := queuedRepo.CreateQueued(ctx, execution); err != nil {
		return nil, fmt.Errorf("create queued execution: %w", err)
	}
	return execution, nil
}

// QueueRecovery performs a read-only eligibility assessment, then atomically
// creates a PENDING RECOVERY execution and its RECOVER job. The worker repeats
// reconciliation under the validation database advisory lock before any DDL.
func (s *MigrationExecutionService) QueueRecovery(
	ctx context.Context,
	sourceExecutionID int64,
) (*migrationexecution.Execution, error) {
	if sourceExecutionID <= 0 {
		return nil, fmt.Errorf("%w: invalid source execution ID", ErrInvalidInput)
	}

	source, err := s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("load recovery source execution: %w", err)
	}
	if source == nil {
		return nil, migrationexecution.ErrRecoveryNotAllowed
	}
	if err := migrationexecution.ValidateRecoverySource(source, source.PlanID); err != nil {
		return nil, err
	}

	queuedRepo, ok := s.executions.(QueuedRecoveryRepository)
	if !ok {
		return nil, ErrQueueUnavailable
	}

	assessment, err := s.AssessRecovery(ctx, sourceExecutionID)
	if err != nil {
		return nil, err
	}
	if assessment == nil {
		return nil, fmt.Errorf("recovery assessment returned no result")
	}
	if !assessment.Eligible {
		return nil, fmt.Errorf("%w: %s", migrationexecution.ErrRecoveryBlocked, assessment.Reason)
	}

	parentID := source.ID
	recovery := &migrationexecution.Execution{
		PlanID:                source.PlanID,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &parentID,
	}
	if err := queuedRepo.CreateRecoveryQueued(ctx, recovery); err != nil {
		return nil, fmt.Errorf("create queued recovery execution: %w", err)
	}
	return recovery, nil
}

// Execute creates an execution record and processes it synchronously. The
// processing logic is also exposed through ExecuteExisting so a background
// worker can process an execution that was already created with a durable job.
func (s *MigrationExecutionService) Execute(ctx context.Context, planID int64) (*migrationexecution.Execution, error) {
	if planID <= 0 {
		return nil, fmt.Errorf("%w: invalid migration plan ID", ErrInvalidInput)
	}
	plan, err := s.plans.GetByID(ctx, planID)
	if err != nil {
		return nil, fmt.Errorf("load migration plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate migration plan: %w", err)
	}
	if plan.TargetConnectionID <= 0 {
		return nil, fmt.Errorf("migration plan has no target connection")
	}

	execution := &migrationexecution.Execution{
		PlanID:        plan.ID,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	if err := s.executions.Create(ctx, execution); err != nil {
		return nil, fmt.Errorf("create execution record: %w", err)
	}
	return s.ExecuteExisting(ctx, execution.ID)
}

// ExecuteExisting processes an already-persisted INITIAL execution. It never
// creates an execution row or queue job. A worker must call this with the
// execution_id stored on its claimed EXECUTE job.
func (s *MigrationExecutionService) ExecuteExisting(
	ctx context.Context,
	executionID int64,
) (result *migrationexecution.Execution, retErr error) {
	if executionID <= 0 {
		return nil, fmt.Errorf("%w: invalid migration execution ID", ErrInvalidInput)
	}
	execution, err := s.executions.GetByID(ctx, executionID)
	if err != nil {
		return nil, fmt.Errorf("load queued execution: %w", err)
	}
	if execution.ExecutionKind != migrationexecution.ExecutionKindInitial || execution.RecoveryOfExecutionID != nil {
		return nil, fmt.Errorf("execution %d is not an INITIAL execution", executionID)
	}
	if execution.Status != migrationexecution.ExecutionPending {
		return nil, fmt.Errorf("execution %d is not PENDING (status %s)", executionID, execution.Status)
	}

	processingStarted := false
	defer func() {
		if retErr != nil && !processingStarted {
			_ = s.executions.TransitionExecution(
				context.Background(), executionID,
				migrationexecution.ExecutionPending,
				migrationexecution.ExecutionCancelled,
				fmt.Sprintf("queued execution could not start: %v", retErr),
			)
		}
	}()

	plan, err := s.plans.GetByID(ctx, execution.PlanID)
	if err != nil {
		return nil, fmt.Errorf("load migration plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate migration plan: %w", err)
	}
	if plan.TargetConnectionID <= 0 {
		return nil, fmt.Errorf("migration plan has no target connection")
	}
	if err := s.executions.TransitionExecution(ctx, execution.ID, migrationexecution.ExecutionPending, migrationexecution.ExecutionRunning, ""); err != nil {
		return nil, fmt.Errorf("start execution record: %w", err)
	}
	processingStarted = true

	db, err := s.databases.OpenValidationDatabase(ctx, plan.TargetConnectionID)
	if err != nil {
		_ = s.executions.TransitionExecution(ctx, execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, err.Error())
		return s.executions.GetByID(ctx, execution.ID)
	}
	defer db.Close()

	// MySQL advisory locks are session-scoped. Pin execution to one connection
	// so the lock and DDL statements use the same server session.
	conn, err := db.Conn(ctx)
	if err != nil {
		message := fmt.Sprintf("acquire validation DB connection: %v", err)
		_ = s.executions.TransitionExecution(context.Background(), execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, message)
		return s.executions.GetByID(context.Background(), execution.ID)
	}
	defer conn.Close()

	const validationLockName = "gomigrate:execution:gomigrate_execution_test"
	var lockAcquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", validationLockName).Scan(&lockAcquired); err != nil || !lockAcquired.Valid || lockAcquired.Int64 != 1 {
		message := "validation database is busy; another migration execution holds the lock"
		if err != nil {
			message = fmt.Sprintf("acquire validation database lock: %v", err)
		}
		_ = s.executions.TransitionExecution(context.Background(), execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, message)
		return s.executions.GetByID(context.Background(), execution.ID)
	}
	defer func() {
		var released sql.NullInt64
		_ = conn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", validationLockName).Scan(&released)
	}()

	var selectedDatabase string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selectedDatabase); err != nil || selectedDatabase != ExecutionDatabaseName {
		message := fmt.Sprintf("refusing execution: validation connection selected database %q", selectedDatabase)
		if err != nil {
			message = fmt.Sprintf("verify validation database on execution connection: %v", err)
		}
		_ = s.executions.TransitionExecution(context.Background(), execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, message)
		return s.executions.GetByID(context.Background(), execution.ID)
	}

	for _, op := range plan.Operations {
		if err := ctx.Err(); err != nil {
			_ = s.executions.TransitionExecution(context.Background(), execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, err.Error())
			return s.executions.GetByID(context.Background(), execution.ID)
		}
		if err := s.executions.TransitionOperation(ctx, execution.ID, op.ID, migrationexecution.OperationPending, migrationexecution.OperationRunning, ""); err != nil {
			_ = s.executions.TransitionExecution(ctx, execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, err.Error())
			return nil, fmt.Errorf("start operation %d: %w", op.ID, err)
		}
		if _, err := conn.ExecContext(ctx, op.SQL); err != nil {
			background := context.Background()
			_ = s.executions.TransitionOperation(background, execution.ID, op.ID, migrationexecution.OperationRunning, migrationexecution.OperationFailed, err.Error())
			for _, remaining := range plan.Operations {
				if remaining.ID > op.ID {
					_ = s.executions.TransitionOperation(background, execution.ID, remaining.ID, migrationexecution.OperationPending, migrationexecution.OperationSkipped, "Skipped because an earlier operation failed")
				}
			}
			_ = s.executions.TransitionExecution(background, execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, fmt.Sprintf("operation %d failed: %v", op.ID, err))
			return s.executions.GetByID(background, execution.ID)
		}
		if err := s.executions.TransitionOperation(ctx, execution.ID, op.ID, migrationexecution.OperationRunning, migrationexecution.OperationCompleted, ""); err != nil {
			_ = s.executions.TransitionExecution(context.Background(), execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, err.Error())
			return nil, fmt.Errorf("record completion of operation %d: %w", op.ID, err)
		}
	}
	if err := s.executions.TransitionExecution(ctx, execution.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionCompleted, ""); err != nil {
		return nil, fmt.Errorf("complete execution record: %w", err)
	}
	return s.executions.GetByID(ctx, execution.ID)
}

func (s *MigrationExecutionService) GetByID(ctx context.Context, id int64) (*migrationexecution.Execution, error) {
	if id <= 0 {
		return nil, fmt.Errorf("%w: invalid execution ID", ErrInvalidInput)
	}
	return s.executions.GetByID(ctx, id)
}

// StaleExecutionReport provides read-only diagnostics for executions that may
// have been interrupted. It deliberately makes no recovery or retry decisions.
func (s *MigrationExecutionService) StaleExecutionReport(ctx context.Context, olderThanMinutes int) ([]migrationexecution.Execution, error) {
	if olderThanMinutes < 1 || olderThanMinutes > 10080 {
		return nil, fmt.Errorf("older-than threshold must be between 1 and 10080 minutes")
	}
	stale, err := s.executions.ListStaleRunning(ctx, olderThanMinutes)
	if err != nil {
		return nil, fmt.Errorf("list stale executions: %w", err)
	}
	reports := make([]migrationexecution.Execution, 0, len(stale))
	for _, item := range stale {
		full, err := s.executions.GetByID(ctx, item.ID)
		if err != nil {
			return nil, fmt.Errorf("load stale execution %d: %w", item.ID, err)
		}
		reports = append(reports, *full)
	}
	return reports, nil
}

// ReconciliationReport is a read-only comparison between execution history
// and the current validation database schema.
type ReconciliationReport struct {
	ExecutionID        int64                     `json:"execution_id"`
	PlanID             int64                     `json:"plan_id"`
	ValidationDatabase string                    `json:"validation_database"`
	ExecutionStatus    string                    `json:"execution_status"`
	Operations         []OperationReconciliation `json:"operations"`
	Warning            string                    `json:"warning"`
}

type OperationReconciliation struct {
	OperationID    int    `json:"operation_id"`
	Type           string `json:"type"`
	Table          string `json:"table"`
	RecordedStatus string `json:"recorded_status"`
	SchemaFinding  string `json:"schema_finding"`
	Explanation    string `json:"explanation"`
}

// RecoveryAssessment describes whether a failed execution can safely
// proceed to a separate recovery execution.
//
// This is a read-only assessment. It does not create an execution record
// or execute any migration SQL.
type RecoveryAssessment struct {
	SourceExecutionID int64 `json:"source_execution_id"`
	PlanID            int64 `json:"plan_id"`

	ValidationDatabase string `json:"validation_database"`

	Eligible bool   `json:"eligible"`
	Reason   string `json:"reason"`

	AlreadyPresentOperationIDs []int `json:"already_present_operation_ids"`
	MissingOperationIDs        []int `json:"missing_operation_ids"`

	BlockingOperations []OperationReconciliation `json:"blocking_operations"`

	Operations []OperationReconciliation `json:"operations"`
}

// ReconcileExecution performs read-only object-level verification against
// gomigrate_execution_test. It never executes or retries migration SQL.
func (s *MigrationExecutionService) ReconcileExecution(ctx context.Context, executionID int64) (*ReconciliationReport, error) {
	if executionID <= 0 {
		return nil, fmt.Errorf("%w: invalid execution ID", ErrInvalidInput)
	}
	execution, err := s.executions.GetByID(ctx, executionID)
	if err != nil {
		return nil, fmt.Errorf("load execution: %w", err)
	}
	plan, err := s.plans.GetByID(ctx, execution.PlanID)
	if err != nil {
		return nil, fmt.Errorf("load persisted plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate persisted plan: %w", err)
	}
	db, err := s.databases.OpenValidationDatabase(ctx, plan.TargetConnectionID)
	if err != nil {
		return nil, fmt.Errorf("open validation database: %w", err)
	}
	defer db.Close()
	var selected string
	if err := db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selected); err != nil {
		return nil, fmt.Errorf("verify selected database: %w", err)
	}
	if selected != ExecutionDatabaseName {
		return nil, fmt.Errorf(
			"refusing reconciliation: selected database %q is not %q",
			selected,
			ExecutionDatabaseName,
		)
	}
	schema, err := mysqlclient.DiscoverSchema(ctx, db)
	if err != nil {
		return nil, fmt.Errorf("discover validation schema: %w", err)
	}
	return buildReconciliationReport(execution, plan, schema, selected), nil
}

// buildReconciliationReport is shared by read-only assessment and the
// recovery executor's locked preflight.
func buildReconciliationReport(
	execution *migrationexecution.Execution,
	plan *migrationplan.Plan,
	schema *mysqlclient.Schema,
	selectedDatabase string,
) *ReconciliationReport {
	statuses := make(map[int]string, len(execution.Operations))
	for _, op := range execution.Operations {
		statuses[op.OperationID] = op.Status
	}

	report := &ReconciliationReport{
		ExecutionID:        execution.ID,
		PlanID:             execution.PlanID,
		ValidationDatabase: selectedDatabase,
		ExecutionStatus:    execution.Status,
		Operations:         make([]OperationReconciliation, 0, len(plan.Operations)),
		Warning: "Read-only diagnostic. Schema findings compare persisted expected " +
			"definitions with the current validation database. Legacy operations " +
			"without expected definitions remain AMBIGUOUS. No SQL is executed, " +
			"retried, or rolled back.",
	}

	for _, op := range plan.Operations {
		report.Operations = append(report.Operations, reconcileOperation(op, schema, statuses[op.ID]))
	}
	return report
}

// AssessRecovery performs a read-only preflight for recovering a failed
// execution.
//
// Only FAILED executions with valid execution metadata are eligible as
// recovery sources. Every operation is reconciled before a decision is made.
//
// PRESENT operations are skipped by Recover.
// MISSING operations are candidates for execution.
// MISMATCH, AMBIGUOUS, and unknown findings block recovery.
//
// This method never executes SQL and never creates an execution record.
func (s *MigrationExecutionService) AssessRecovery(
	ctx context.Context,
	sourceExecutionID int64,
) (*RecoveryAssessment, error) {
	if sourceExecutionID <= 0 {
		return nil, fmt.Errorf(
			"%w: invalid source execution ID",
			ErrInvalidInput,
		)
	}

	// Step 1: Load and validate the original execution.
	source, err := s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("load recovery source execution: %w", err)
	}

	if source == nil {
		return nil, migrationexecution.ValidateRecoverySource(source, 0)
	}
	if err := migrationexecution.ValidateRecoverySource(
		source,
		source.PlanID,
	); err != nil {
		return nil, err
	}

	// Step 2: Reconcile the complete persisted plan against the
	// isolated validation database.
	report, err := s.ReconcileExecution(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("reconcile recovery source execution: %w", err)
	}

	// Recheck the status reported by reconciliation. Do not assess recovery
	// if the execution's status changed between the two reads.
	if report.ExecutionStatus != migrationexecution.ExecutionFailed {
		return nil, fmt.Errorf(
			"%w: source execution status changed during recovery assessment",
			migrationexecution.ErrRecoveryNotAllowed,
		)
	}

	return buildRecoveryAssessment(report), nil
}
func buildRecoveryAssessment(
	report *ReconciliationReport,
) *RecoveryAssessment {
	assessment := &RecoveryAssessment{
		SourceExecutionID:          report.ExecutionID,
		PlanID:                     report.PlanID,
		ValidationDatabase:         report.ValidationDatabase,
		Eligible:                   false,
		AlreadyPresentOperationIDs: make([]int, 0),
		MissingOperationIDs:        make([]int, 0),
		BlockingOperations:         make([]OperationReconciliation, 0),
		Operations:                 report.Operations,
	}

	if len(report.Operations) == 0 {
		assessment.Reason = "Recovery is not allowed because the plan contains no operations."
		return assessment
	}

	for _, operation := range report.Operations {
		switch operation.SchemaFinding {
		case findingPresent:
			assessment.AlreadyPresentOperationIDs = append(
				assessment.AlreadyPresentOperationIDs,
				operation.OperationID,
			)

		case findingMissing:
			assessment.MissingOperationIDs = append(
				assessment.MissingOperationIDs,
				operation.OperationID,
			)

		default:
			// MISMATCH, AMBIGUOUS, and unknown findings are all blocking.
			assessment.BlockingOperations = append(
				assessment.BlockingOperations,
				operation,
			)
		}
	}

	if len(assessment.BlockingOperations) > 0 {
		assessment.Reason = fmt.Sprintf(
			"Recovery is blocked: %d operation(s) have MISMATCH, AMBIGUOUS, or unsupported schema findings.",
			len(assessment.BlockingOperations),
		)
		return assessment
	}

	if len(assessment.MissingOperationIDs) == 0 {
		assessment.Reason = "All operations are already present. No recovery execution is necessary."
		return assessment
	}

	assessment.Eligible = true
	assessment.Reason = fmt.Sprintf(
		"Recovery is eligible. %d operation(s) are already present and %d operation(s) are missing.",
		len(assessment.AlreadyPresentOperationIDs),
		len(assessment.MissingOperationIDs),
	)

	return assessment
}

// Recover starts a separate recovery execution for a FAILED source execution.
// It reconciles the complete schema while holding the validation database's
// advisory lock, then skips PRESENT operations and executes only MISSING ones.
func (s *MigrationExecutionService) Recover(
	ctx context.Context,
	sourceExecutionID int64,
) (*migrationexecution.Execution, error) {
	if sourceExecutionID <= 0 {
		return nil, fmt.Errorf("%w: invalid source execution ID", ErrInvalidInput)
	}

	source, err := s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("load recovery source execution: %w", err)
	}
	if source == nil {
		return nil, migrationexecution.ValidateRecoverySource(source, 0)
	}
	if err := migrationexecution.ValidateRecoverySource(source, source.PlanID); err != nil {
		return nil, err
	}

	plan, err := s.plans.GetByID(ctx, source.PlanID)
	if err != nil {
		return nil, fmt.Errorf("load persisted migration plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate persisted migration plan: %w", err)
	}
	if plan.TargetConnectionID <= 0 {
		return nil, fmt.Errorf("migration plan has no target connection")
	}

	db, err := s.databases.OpenValidationDatabase(ctx, plan.TargetConnectionID)
	if err != nil {
		return nil, fmt.Errorf("open validation database: %w", err)
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open pinned validation database connection: %w", err)
	}
	defer conn.Close()

	const validationLockName = "gomigrate:execution:gomigrate_execution_test"
	var lockAcquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", validationLockName).Scan(&lockAcquired); err != nil {
		return nil, fmt.Errorf("acquire validation database lock: %w", err)
	}
	if !lockAcquired.Valid || lockAcquired.Int64 != 1 {
		return nil, fmt.Errorf("validation database is busy; another migration execution holds the lock")
	}
	defer func() {
		var released sql.NullInt64
		_ = conn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", validationLockName).Scan(&released)
	}()

	var selectedDatabase string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selectedDatabase); err != nil {
		return nil, fmt.Errorf("verify validation database on pinned connection: %w", err)
	}
	if selectedDatabase != ExecutionDatabaseName {
		return nil, fmt.Errorf(
			"refusing recovery: validation connection selected database %q, expected %q",
			selectedDatabase,
			ExecutionDatabaseName,
		)
	}

	// Re-read the source after acquiring the lock. The repository performs a
	// final FOR UPDATE status/lineage check when it creates the recovery row.
	source, err = s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("reload recovery source execution: %w", err)
	}
	if err := migrationexecution.ValidateRecoverySource(source, plan.ID); err != nil {
		return nil, err
	}

	schema, err := mysqlclient.DiscoverSchema(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("discover validation schema on pinned connection: %w", err)
	}
	report := buildReconciliationReport(source, plan, schema, selectedDatabase)
	assessment := buildRecoveryAssessment(report)
	if !assessment.Eligible {
		return nil, fmt.Errorf("%w: %s", migrationexecution.ErrRecoveryBlocked, assessment.Reason)
	}

	// Persist a separate recovery execution only after the locked preflight
	// confirms that at least one operation is MISSING and none are ambiguous.
	parentID := source.ID
	recovery := &migrationexecution.Execution{
		PlanID:                plan.ID,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &parentID,
	}
	if err := s.executions.CreateRecovery(ctx, recovery); err != nil {
		return nil, fmt.Errorf("create recovery execution: %w", err)
	}

	if err := s.executions.TransitionExecution(
		ctx, recovery.ID,
		migrationexecution.ExecutionPending,
		migrationexecution.ExecutionRunning,
		"",
	); err != nil {
		// A recovery row has already been committed by CreateRecovery. If the
		// transition to RUNNING fails, make a best-effort cancellation so its
		// generated active_plan_id no longer blocks future attempts.
		cancelErr := s.executions.TransitionExecution(
			context.Background(),
			recovery.ID,
			migrationexecution.ExecutionPending,
			migrationexecution.ExecutionCancelled,
			fmt.Sprintf("recovery could not start: %v", err),
		)
		if cancelErr != nil {
			return nil, fmt.Errorf(
				"start recovery execution: %v; cancel pending recovery: %w",
				err,
				cancelErr,
			)
		}
		return nil, fmt.Errorf("start recovery execution: %w", err)
	}

	findingByOperationID := make(map[int]string, len(report.Operations))
	for _, item := range report.Operations {
		findingByOperationID[item.OperationID] = item.SchemaFinding
	}

	failRecovery := func(operationID int, operationIsRunning bool, cause error) (*migrationexecution.Execution, error) {
		background := context.Background()
		if operationID > 0 && operationIsRunning {
			_ = s.executions.TransitionOperation(
				background, recovery.ID, operationID,
				migrationexecution.OperationRunning,
				migrationexecution.OperationFailed,
				cause.Error(),
			)
		}
		for _, pending := range plan.Operations {
			shouldSkip := pending.ID > operationID
			if !operationIsRunning && pending.ID >= operationID {
				shouldSkip = true
			}
			if operationID == 0 {
				shouldSkip = true
			}
			if shouldSkip {
				_ = s.executions.TransitionOperation(
					background, recovery.ID, pending.ID,
					migrationexecution.OperationPending,
					migrationexecution.OperationSkipped,
					"Skipped because an earlier recovery operation failed",
				)
			}
		}
		_ = s.executions.TransitionExecution(
			background, recovery.ID,
			migrationexecution.ExecutionRunning,
			migrationexecution.ExecutionFailed,
			cause.Error(),
		)
		result, getErr := s.executions.GetByID(background, recovery.ID)
		if getErr != nil {
			return nil, fmt.Errorf("recovery failed: %v; reload recovery record: %w", cause, getErr)
		}
		return result, nil
	}

	for _, op := range plan.Operations {
		if err := ctx.Err(); err != nil {
			return failRecovery(0, false, err)
		}

		switch findingByOperationID[op.ID] {
		case findingPresent:
			if err := s.executions.TransitionOperation(
				ctx, recovery.ID, op.ID,
				migrationexecution.OperationPending,
				migrationexecution.OperationSkipped,
				"Skipped because schema reconciliation confirmed the expected definition is already present",
			); err != nil {
				return failRecovery(op.ID, false, fmt.Errorf("record skipped operation %d: %w", op.ID, err))
			}

		case findingMissing:
			if err := s.executions.TransitionOperation(
				ctx, recovery.ID, op.ID,
				migrationexecution.OperationPending,
				migrationexecution.OperationRunning,
				"",
			); err != nil {
				return failRecovery(op.ID, false, fmt.Errorf("start recovery operation %d: %w", op.ID, err))
			}
			if _, err := conn.ExecContext(ctx, op.SQL); err != nil {
				return failRecovery(op.ID, true, fmt.Errorf("recovery operation %d failed: %w", op.ID, err))
			}
			if err := s.executions.TransitionOperation(
				ctx, recovery.ID, op.ID,
				migrationexecution.OperationRunning,
				migrationexecution.OperationCompleted,
				"",
			); err != nil {
				return failRecovery(op.ID, true, fmt.Errorf("record completion of recovery operation %d: %w", op.ID, err))
			}

		default:
			// Findings were validated before persistence. This branch protects
			// against an inconsistent in-memory report rather than executing SQL.
			return failRecovery(op.ID, false, fmt.Errorf("%w: operation %d has unsupported finding %q", migrationexecution.ErrRecoveryBlocked, op.ID, findingByOperationID[op.ID]))
		}
	}

	if err := s.executions.TransitionExecution(
		ctx, recovery.ID,
		migrationexecution.ExecutionRunning,
		migrationexecution.ExecutionCompleted,
		"",
	); err != nil {
		_ = s.executions.TransitionExecution(
			context.Background(), recovery.ID,
			migrationexecution.ExecutionRunning,
			migrationexecution.ExecutionFailed,
			err.Error(),
		)
		return nil, fmt.Errorf("complete recovery execution: %w", err)
	}
	return s.executions.GetByID(ctx, recovery.ID)
}

// RecoverExisting processes an already-created RECOVERY execution. The
// execution and RECOVER job must have been committed together by the queued
// repository path. This method performs the same locked reconciliation
// preflight as Recover, but deliberately does not create another execution.
func (s *MigrationExecutionService) RecoverExisting(
	ctx context.Context,
	recoveryExecutionID int64,
) (result *migrationexecution.Execution, retErr error) {
	if recoveryExecutionID <= 0 {
		return nil, fmt.Errorf("%w: invalid recovery execution ID", ErrInvalidInput)
	}
	recovery, err := s.executions.GetByID(ctx, recoveryExecutionID)
	if err != nil {
		return nil, fmt.Errorf("load queued recovery execution: %w", err)
	}
	if recovery.ExecutionKind != migrationexecution.ExecutionKindRecovery || recovery.RecoveryOfExecutionID == nil {
		return nil, fmt.Errorf("execution %d is not a valid RECOVERY execution", recoveryExecutionID)
	}
	if recovery.Status != migrationexecution.ExecutionPending {
		return nil, fmt.Errorf("recovery execution %d is not PENDING (status %s)", recoveryExecutionID, recovery.Status)
	}

	processingStarted := false
	defer func() {
		if retErr != nil && !processingStarted {
			_ = s.executions.TransitionExecution(
				context.Background(), recoveryExecutionID,
				migrationexecution.ExecutionPending,
				migrationexecution.ExecutionCancelled,
				fmt.Sprintf("queued recovery could not start: %v", retErr),
			)
		}
	}()

	sourceExecutionID := *recovery.RecoveryOfExecutionID
	source, err := s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("load recovery source execution: %w", err)
	}
	if err := migrationexecution.ValidateRecoverySource(source, recovery.PlanID); err != nil {
		return nil, err
	}

	plan, err := s.plans.GetByID(ctx, recovery.PlanID)
	if err != nil {
		return nil, fmt.Errorf("load persisted migration plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, fmt.Errorf("validate persisted migration plan: %w", err)
	}
	if plan.TargetConnectionID <= 0 {
		return nil, fmt.Errorf("migration plan has no target connection")
	}

	db, err := s.databases.OpenValidationDatabase(ctx, plan.TargetConnectionID)
	if err != nil {
		return nil, fmt.Errorf("open validation database: %w", err)
	}
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open pinned validation database connection: %w", err)
	}
	defer conn.Close()

	const validationLockName = "gomigrate:execution:gomigrate_execution_test"
	var lockAcquired sql.NullInt64
	if err := conn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", validationLockName).Scan(&lockAcquired); err != nil {
		return nil, fmt.Errorf("acquire validation database lock: %w", err)
	}
	if !lockAcquired.Valid || lockAcquired.Int64 != 1 {
		return nil, fmt.Errorf("validation database is busy; another migration execution holds the lock")
	}
	defer func() {
		var released sql.NullInt64
		_ = conn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", validationLockName).Scan(&released)
	}()

	var selectedDatabase string
	if err := conn.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selectedDatabase); err != nil {
		return nil, fmt.Errorf("verify validation database on pinned connection: %w", err)
	}
	if selectedDatabase != ExecutionDatabaseName {
		return nil, fmt.Errorf("refusing recovery: validation connection selected database %q, expected %q", selectedDatabase, ExecutionDatabaseName)
	}

	// Re-read both records after acquiring the lock so the worker does not
	// proceed using stale status or lineage information.
	recovery, err = s.executions.GetByID(ctx, recoveryExecutionID)
	if err != nil {
		return nil, fmt.Errorf("reload queued recovery execution: %w", err)
	}
	if recovery.Status != migrationexecution.ExecutionPending || recovery.ExecutionKind != migrationexecution.ExecutionKindRecovery || recovery.RecoveryOfExecutionID == nil || *recovery.RecoveryOfExecutionID != sourceExecutionID {
		return nil, fmt.Errorf("queued recovery execution changed before processing")
	}
	source, err = s.executions.GetByID(ctx, sourceExecutionID)
	if err != nil {
		return nil, fmt.Errorf("reload recovery source execution: %w", err)
	}
	if err := migrationexecution.ValidateRecoverySource(source, plan.ID); err != nil {
		return nil, err
	}

	schema, err := mysqlclient.DiscoverSchema(ctx, conn)
	if err != nil {
		return nil, fmt.Errorf("discover validation schema on pinned connection: %w", err)
	}
	report := buildReconciliationReport(source, plan, schema, selectedDatabase)
	assessment := buildRecoveryAssessment(report)
	if !assessment.Eligible {
		return nil, fmt.Errorf("%w: %s", migrationexecution.ErrRecoveryBlocked, assessment.Reason)
	}

	if err := s.executions.TransitionExecution(ctx, recovery.ID, migrationexecution.ExecutionPending, migrationexecution.ExecutionRunning, ""); err != nil {
		return nil, fmt.Errorf("start queued recovery execution: %w", err)
	}
	processingStarted = true

	findingByOperationID := make(map[int]string, len(report.Operations))
	for _, item := range report.Operations {
		findingByOperationID[item.OperationID] = item.SchemaFinding
	}

	failRecovery := func(operationID int, operationIsRunning bool, cause error) (*migrationexecution.Execution, error) {
		background := context.Background()
		if operationID > 0 && operationIsRunning {
			_ = s.executions.TransitionOperation(background, recovery.ID, operationID, migrationexecution.OperationRunning, migrationexecution.OperationFailed, cause.Error())
		}
		for _, pending := range plan.Operations {
			shouldSkip := pending.ID > operationID
			if !operationIsRunning && pending.ID >= operationID {
				shouldSkip = true
			}
			if operationID == 0 {
				shouldSkip = true
			}
			if shouldSkip {
				_ = s.executions.TransitionOperation(background, recovery.ID, pending.ID, migrationexecution.OperationPending, migrationexecution.OperationSkipped, "Skipped because an earlier recovery operation failed")
			}
		}
		_ = s.executions.TransitionExecution(background, recovery.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, cause.Error())
		result, getErr := s.executions.GetByID(background, recovery.ID)
		if getErr != nil {
			return nil, fmt.Errorf("recovery failed: %v; reload recovery record: %w", cause, getErr)
		}
		return result, nil
	}

	for _, op := range plan.Operations {
		if err := ctx.Err(); err != nil {
			return failRecovery(0, false, err)
		}
		switch findingByOperationID[op.ID] {
		case findingPresent:
			if err := s.executions.TransitionOperation(ctx, recovery.ID, op.ID, migrationexecution.OperationPending, migrationexecution.OperationSkipped, "Skipped because schema reconciliation confirmed the expected definition is already present"); err != nil {
				return failRecovery(op.ID, false, fmt.Errorf("record skipped operation %d: %w", op.ID, err))
			}
		case findingMissing:
			if err := s.executions.TransitionOperation(ctx, recovery.ID, op.ID, migrationexecution.OperationPending, migrationexecution.OperationRunning, ""); err != nil {
				return failRecovery(op.ID, false, fmt.Errorf("start recovery operation %d: %w", op.ID, err))
			}
			if _, err := conn.ExecContext(ctx, op.SQL); err != nil {
				return failRecovery(op.ID, true, fmt.Errorf("recovery operation %d failed: %w", op.ID, err))
			}
			if err := s.executions.TransitionOperation(ctx, recovery.ID, op.ID, migrationexecution.OperationRunning, migrationexecution.OperationCompleted, ""); err != nil {
				return failRecovery(op.ID, true, fmt.Errorf("record completion of recovery operation %d: %w", op.ID, err))
			}
		default:
			return failRecovery(op.ID, false, fmt.Errorf("%w: operation %d has unsupported finding %q", migrationexecution.ErrRecoveryBlocked, op.ID, findingByOperationID[op.ID]))
		}
	}

	if err := s.executions.TransitionExecution(ctx, recovery.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionCompleted, ""); err != nil {
		_ = s.executions.TransitionExecution(context.Background(), recovery.ID, migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed, err.Error())
		return nil, fmt.Errorf("complete queued recovery execution: %w", err)
	}
	return s.executions.GetByID(ctx, recovery.ID)
}
