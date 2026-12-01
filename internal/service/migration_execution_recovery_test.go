package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

type recoveryTestExecutionRepository struct {
	source                    *migrationexecution.Execution
	recovery                  *migrationexecution.Execution
	createdRecovery           bool
	operationCount            int
	failStartExecutionOnce    bool
	failCompleteOperationOnce bool
}

func (r *recoveryTestExecutionRepository) Create(context.Context, *migrationexecution.Execution) error {
	return fmt.Errorf("unexpected initial execution creation")
}

func (r *recoveryTestExecutionRepository) CreateRecovery(_ context.Context, execution *migrationexecution.Execution) error {
	if r.createdRecovery {
		return fmt.Errorf("recovery already created")
	}
	r.createdRecovery = true
	execution.ID = 99
	execution.Status = migrationexecution.ExecutionPending
	count := r.operationCount
	if count == 0 {
		count = 1
	}
	execution.Operations = make([]migrationexecution.Operation, 0, count)
	for i := 1; i <= count; i++ {
		execution.Operations = append(execution.Operations, migrationexecution.Operation{
			ExecutionID: execution.ID,
			OperationID: i,
			Type:        "CREATE_TABLE",
			Table:       "customers",
			Status:      migrationexecution.OperationPending,
		})
	}
	r.recovery = execution
	return nil
}

func (r *recoveryTestExecutionRepository) GetByID(_ context.Context, id int64) (*migrationexecution.Execution, error) {
	if r.source != nil && r.source.ID == id {
		copy := *r.source
		return &copy, nil
	}
	if r.recovery != nil && r.recovery.ID == id {
		copy := *r.recovery
		return &copy, nil
	}
	return nil, fmt.Errorf("execution %d not found", id)
}

func (r *recoveryTestExecutionRepository) TransitionExecution(_ context.Context, id int64, from, to, message string) error {
	if r.recovery == nil || r.recovery.ID != id || r.recovery.Status != from {
		return fmt.Errorf("unexpected execution transition %d: %s -> %s", id, from, to)
	}
	if r.failStartExecutionOnce && from == migrationexecution.ExecutionPending && to == migrationexecution.ExecutionRunning {
		r.failStartExecutionOnce = false
		return errors.New("simulated metadata database failure while starting recovery")
	}
	if err := migrationexecution.ValidExecutionTransition(from, to); err != nil {
		return err
	}
	r.recovery.Status = to
	r.recovery.ErrorMessage = message
	return nil
}

func (r *recoveryTestExecutionRepository) TransitionOperation(_ context.Context, executionID int64, operationID int, from, to, message string) error {
	if r.recovery == nil || r.recovery.ID != executionID {
		return fmt.Errorf("recovery execution not found")
	}
	for i := range r.recovery.Operations {
		op := &r.recovery.Operations[i]
		if op.OperationID == operationID && op.Status == from {
			if r.failCompleteOperationOnce && from == migrationexecution.OperationRunning && to == migrationexecution.OperationCompleted {
				r.failCompleteOperationOnce = false
				return errors.New("simulated metadata database failure while recording DDL completion")
			}
			if err := migrationexecution.ValidOperationTransition(from, to); err != nil {
				return err
			}
			op.Status = to
			op.ErrorMessage = message
			return nil
		}
	}
	return fmt.Errorf("operation %d not found in status %s", operationID, from)
}

func (r *recoveryTestExecutionRepository) ListStaleRunning(context.Context, int) ([]migrationexecution.Execution, error) {
	return nil, nil
}

type recoveryTestPlanRepository struct{ plan *migrationplan.Plan }

func (r *recoveryTestPlanRepository) GetByID(_ context.Context, id int64) (*migrationplan.Plan, error) {
	if r.plan == nil || r.plan.ID != id {
		return nil, fmt.Errorf("plan not found")
	}
	return r.plan, nil
}

type recoveryTestDatabaseProvider struct{ db *sql.DB }

func (p *recoveryTestDatabaseProvider) OpenValidationDatabase(context.Context, int64) (*sql.DB, error) {
	return p.db, nil
}

func newRecoveryTestPlan() *migrationplan.Plan {
	table := mysqlclient.Table{
		Name:      "customers",
		Type:      "BASE TABLE",
		Engine:    "InnoDB",
		Charset:   "utf8mb4",
		Collation: "utf8mb4_0900_ai_ci",
		Columns:   []mysqlclient.Column{},
		Indexes:   []mysqlclient.Index{},
	}
	return &migrationplan.Plan{
		ID:                 2,
		SourceConnectionID: 1,
		TargetConnectionID: 3,
		SourceDatabase:     "source_db",
		TargetDatabase:     "target_db",
		Operations: []migrationplan.Operation{{
			ID:                 1,
			Type:               "CREATE_TABLE",
			Table:              "customers",
			Description:        "Create customers table",
			SQL:                "CREATE TABLE `customers` (`id` BIGINT NOT NULL)",
			RiskLevel:          "MEDIUM",
			ExpectedDefinition: mustJSON(table),
		}},
	}
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}

func newRecoveryTestSQLMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create SQL mock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

func expectRecoveryEmptySchema(mock sqlmock.Sqlmock) {
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "table_type", "engine", "table_collation", "character_set_name",
		}))
}

func TestRecoverExecutesOnlyMissingOperations(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mock)
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE `customers` (`id` BIGINT NOT NULL)")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	execution, err := service.Recover(context.Background(), source.ID)
	if err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}
	if execution.ID != 99 || execution.Status != migrationexecution.ExecutionCompleted {
		t.Fatalf("unexpected recovery execution: %+v", execution)
	}
	if execution.ExecutionKind != migrationexecution.ExecutionKindRecovery || execution.RecoveryOfExecutionID == nil || *execution.RecoveryOfExecutionID != source.ID {
		t.Fatalf("recovery lineage was not preserved: %+v", execution)
	}
	if len(execution.Operations) != 1 || execution.Operations[0].Status != migrationexecution.OperationCompleted {
		t.Fatalf("expected missing operation to complete: %+v", execution.Operations)
	}
	if !repo.createdRecovery {
		t.Fatal("expected a separate recovery execution to be created")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverBlocksMismatchBeforeCreatingRecovery(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "table_type", "engine", "table_collation", "character_set_name",
		}).AddRow("customers", "BASE TABLE", "MyISAM", "utf8mb4_0900_ai_ci", "utf8mb4"))
	mock.ExpectQuery("(?s)SELECT\\s+column_name,.*FROM information_schema\\.columns.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"column_name", "data_type", "column_type", "is_nullable", "column_default", "column_key", "extra", "ordinal_position",
	}))
	mock.ExpectQuery("(?s)SELECT\\s+index_name,.*FROM information_schema\\.statistics.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"index_name", "non_unique", "column_name", "expression", "sub_part", "collation", "index_type",
	}))
	mock.ExpectQuery("(?s)SELECT\\s+kcu\\.constraint_name,.*FROM information_schema\\.key_column_usage.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"constraint_name", "column_name", "referenced_table_name", "referenced_column_name", "update_rule", "delete_rule",
	}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := service.Recover(context.Background(), source.ID)
	if !errors.Is(err, migrationexecution.ErrRecoveryBlocked) {
		t.Fatalf("error = %v, want ErrRecoveryBlocked", err)
	}
	if repo.createdRecovery {
		t.Fatal("recovery record must not be created when reconciliation blocks recovery")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverSkipsPresentOperationsAndExecutesMissingOnes(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "table_type", "engine", "table_collation", "character_set_name",
		}).AddRow("customers", "BASE TABLE", "InnoDB", "utf8mb4_0900_ai_ci", "utf8mb4"))
	mock.ExpectQuery("(?s)SELECT\\s+column_name,.*FROM information_schema\\.columns.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"column_name", "data_type", "column_type", "is_nullable", "column_default", "column_key", "extra", "ordinal_position",
	}))
	mock.ExpectQuery("(?s)SELECT\\s+index_name,.*FROM information_schema\\.statistics.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"index_name", "non_unique", "column_name", "expression", "sub_part", "collation", "index_type",
	}))
	mock.ExpectQuery("(?s)SELECT\\s+kcu\\.constraint_name,.*FROM information_schema\\.key_column_usage.*table_name = \\?").
		WithArgs("customers").WillReturnRows(sqlmock.NewRows([]string{
		"constraint_name", "column_name", "referenced_table_name", "referenced_column_name", "update_rule", "delete_rule",
	}))
	mock.ExpectExec(regexp.QuoteMeta("ALTER TABLE `customers` ADD COLUMN `email` VARCHAR(255) NULL")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	plan := newRecoveryTestPlan()
	column := mysqlclient.Column{Name: "email", DataType: "varchar", ColumnType: "varchar(255)", Nullable: true}
	plan.Operations = append(plan.Operations, migrationplan.Operation{
		ID: 2, Type: "ADD_COLUMN", Table: "customers",
		Description: "Add email column",
		SQL:         "ALTER TABLE `customers` ADD COLUMN `email` VARCHAR(255) NULL",
		RiskLevel:   "MEDIUM", ExpectedDefinition: mustJSON(column),
	})

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source, operationCount: 2}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: plan},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	execution, err := service.Recover(context.Background(), source.ID)
	if err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}
	if execution.Status != migrationexecution.ExecutionCompleted {
		t.Fatalf("execution status = %s, want COMPLETED", execution.Status)
	}
	if len(execution.Operations) != 2 {
		t.Fatalf("operation count = %d, want 2", len(execution.Operations))
	}
	if execution.Operations[0].Status != migrationexecution.OperationSkipped {
		t.Errorf("present operation status = %s, want SKIPPED", execution.Operations[0].Status)
	}
	if execution.Operations[1].Status != migrationexecution.OperationCompleted {
		t.Errorf("missing operation status = %s, want COMPLETED", execution.Operations[1].Status)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverMarksFailedOperationAndSkipsRemainingOperations(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mock)

	plan := newRecoveryTestPlan()
	ordersTable := mysqlclient.Table{
		Name:      "orders",
		Type:      "BASE TABLE",
		Engine:    "InnoDB",
		Charset:   "utf8mb4",
		Collation: "utf8mb4_0900_ai_ci",
		Columns:   []mysqlclient.Column{},
		Indexes:   []mysqlclient.Index{},
	}
	plan.Operations = append(plan.Operations, migrationplan.Operation{
		ID: 2, Type: "CREATE_TABLE", Table: "orders",
		Description: "Create orders table",
		SQL:         "CREATE TABLE `orders` (`id` BIGINT NOT NULL)",
		RiskLevel:   "MEDIUM", ExpectedDefinition: mustJSON(ordersTable),
	})
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE `customers` (`id` BIGINT NOT NULL)")).
		WillReturnError(errors.New("simulated MySQL DDL failure"))
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source, operationCount: 2}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: plan},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	execution, err := service.Recover(context.Background(), source.ID)
	if err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}
	if execution.Status != migrationexecution.ExecutionFailed {
		t.Fatalf("execution status = %s, want FAILED", execution.Status)
	}
	if len(execution.Operations) != 2 {
		t.Fatalf("operation count = %d, want 2", len(execution.Operations))
	}
	if execution.Operations[0].Status != migrationexecution.OperationFailed {
		t.Errorf("first operation status = %s, want FAILED", execution.Operations[0].Status)
	}
	if execution.Operations[1].Status != migrationexecution.OperationSkipped {
		t.Errorf("second operation status = %s, want SKIPPED", execution.Operations[1].Status)
	}
	if !repo.createdRecovery {
		t.Fatal("expected a separate recovery execution to be created")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverDoesNotCreateRecordWhenValidationLockIsBusy(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(0))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := service.Recover(context.Background(), source.ID)
	if err == nil || !strings.Contains(err.Error(), "validation database is busy") {
		t.Fatalf("Recover error = %v, want validation database busy", err)
	}
	if repo.createdRecovery {
		t.Fatal("recovery record must not be created while the validation lock is busy")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverRefusesUnexpectedDatabaseBeforeCreatingRecord(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	expectDatabaseSelection(mock, "target_db")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := service.Recover(context.Background(), source.ID)
	if err == nil || !strings.Contains(err.Error(), "refusing recovery") {
		t.Fatalf("Recover error = %v, want unexpected database refusal", err)
	}
	if repo.createdRecovery {
		t.Fatal("recovery record must not be created for an unexpected database")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverCancelsPendingRecordWhenStartTransitionFails(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mock)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{
		source:                 source,
		failStartExecutionOnce: true,
	}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := service.Recover(context.Background(), source.ID)
	if err == nil || !strings.Contains(err.Error(), "start recovery execution") {
		t.Fatalf("Recover error = %v, want start transition failure", err)
	}
	if !repo.createdRecovery {
		t.Fatal("expected recovery record to be created before start transition")
	}
	if repo.recovery.Status != migrationexecution.ExecutionCancelled {
		t.Fatalf("recovery status = %s, want CANCELLED", repo.recovery.Status)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverHandlesCompletionMetadataFailureAfterDDL(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mock)
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE `customers` (`id` BIGINT NOT NULL)")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{
		source:                    source,
		failCompleteOperationOnce: true,
	}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	execution, err := service.Recover(context.Background(), source.ID)
	if err != nil {
		t.Fatalf("Recover returned error: %v", err)
	}
	if execution.Status != migrationexecution.ExecutionFailed {
		t.Fatalf("execution status = %s, want FAILED after metadata persistence failure", execution.Status)
	}
	if len(execution.Operations) != 1 ||
		execution.Operations[0].Status != migrationexecution.OperationFailed {
		t.Fatalf("operation should be recorded FAILED after completion metadata failure: %+v", execution.Operations)
	}
	if !strings.Contains(execution.ErrorMessage, "record completion of recovery operation") {
		t.Fatalf("execution error message does not describe metadata failure: %q", execution.ErrorMessage)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverDoesNotCreateRecordWhenSchemaDiscoveryConnectionFails(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(1))
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	expectDatabaseSelection(mock, ExecutionDatabaseName)
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnError(errors.New("connection reset by peer"))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &recoveryTestExecutionRepository{source: source}
	service := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := service.Recover(context.Background(), source.ID)
	if err == nil || !strings.Contains(err.Error(), "discover validation schema") {
		t.Fatalf("Recover error = %v, want schema discovery connection failure", err)
	}
	if repo.createdRecovery {
		t.Fatal("recovery record must not be created when schema discovery fails")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestConcurrentRecoveriesOnlyOnePassesValidationLock(t *testing.T) {
	dbWinner, mockWinner := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mockWinner)
	mockWinner.ExpectExec(regexp.QuoteMeta("CREATE TABLE `customers` (`id` BIGINT NOT NULL)")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mockWinner.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	dbContender, mockContender := newRecoveryTestSQLMock(t)
	mockContender.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(0))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	winnerRepo := &recoveryTestExecutionRepository{source: source}
	contenderRepo := &recoveryTestExecutionRepository{source: source}
	winnerService := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		winnerRepo,
		&recoveryTestDatabaseProvider{db: dbWinner},
	)
	contenderService := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		contenderRepo,
		&recoveryTestDatabaseProvider{db: dbContender},
	)

	type result struct {
		execution *migrationexecution.Execution
		err       error
	}
	results := make(chan result, 2)
	start := make(chan struct{})
	go func() {
		<-start
		execution, err := winnerService.Recover(context.Background(), source.ID)
		results <- result{execution: execution, err: err}
	}()
	go func() {
		<-start
		execution, err := contenderService.Recover(context.Background(), source.ID)
		results <- result{execution: execution, err: err}
	}()
	close(start)

	first, second := <-results, <-results
	var completed, busy int
	for _, item := range []result{first, second} {
		switch {
		case item.err == nil && item.execution != nil &&
			item.execution.Status == migrationexecution.ExecutionCompleted:
			completed++
		case item.err != nil && strings.Contains(item.err.Error(), "validation database is busy"):
			busy++
		default:
			t.Fatalf("unexpected concurrent recovery result: %+v", item)
		}
	}
	if completed != 1 || busy != 1 {
		t.Fatalf("completed recoveries = %d, busy contenders = %d; want 1 each", completed, busy)
	}
	if !winnerRepo.createdRecovery || contenderRepo.createdRecovery {
		t.Fatalf("unexpected recovery creation: winner=%v contender=%v",
			winnerRepo.createdRecovery, contenderRepo.createdRecovery)
	}
	if err := mockWinner.ExpectationsWereMet(); err != nil {
		t.Fatalf("winner SQL expectations: %v", err)
	}
	if err := mockContender.ExpectationsWereMet(); err != nil {
		t.Fatalf("contender SQL expectations: %v", err)
	}
}

func TestRecoverExistingProcessesPersistedRecoveryWithoutCreatingAnother(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	expectRecoveryEmptySchema(mock)
	mock.ExpectExec(regexp.QuoteMeta("CREATE TABLE `customers` (`id` BIGINT NOT NULL)")).
		WillReturnResult(sqlmock.NewResult(0, 0))
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT RELEASE_LOCK(?)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"RELEASE_LOCK"}).AddRow(1))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	parentID := source.ID
	recovery := &migrationexecution.Execution{
		ID: 99, PlanID: 2, Status: migrationexecution.ExecutionPending,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &parentID,
		Operations: []migrationexecution.Operation{{
			ExecutionID: 99, OperationID: 1, Type: "CREATE_TABLE",
			Table: "customers", Status: migrationexecution.OperationPending,
		}},
	}
	repo := &recoveryTestExecutionRepository{source: source, recovery: recovery}
	svc := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	result, err := svc.RecoverExisting(context.Background(), recovery.ID)
	if err != nil {
		t.Fatalf("RecoverExisting returned error: %v", err)
	}
	if result.ID != recovery.ID || result.Status != migrationexecution.ExecutionCompleted {
		t.Fatalf("unexpected recovery execution: %+v", result)
	}
	if result.RecoveryOfExecutionID == nil || *result.RecoveryOfExecutionID != source.ID {
		t.Fatalf("recovery lineage changed: %+v", result)
	}
	if repo.createdRecovery {
		t.Fatal("RecoverExisting must not create another recovery execution")
	}
	if len(result.Operations) != 1 || result.Operations[0].Status != migrationexecution.OperationCompleted {
		t.Fatalf("expected existing recovery operation to complete: %+v", result.Operations)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestRecoverExistingCancelsPendingRecordWhenValidationLockIsBusy(t *testing.T) {
	db, mock := newRecoveryTestSQLMock(t)
	const lockName = "gomigrate:execution:gomigrate_execution_test"
	mock.ExpectQuery(regexp.QuoteMeta("SELECT GET_LOCK(?, 0)")).
		WithArgs(lockName).
		WillReturnRows(sqlmock.NewRows([]string{"GET_LOCK"}).AddRow(0))

	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	parentID := source.ID
	recovery := &migrationexecution.Execution{
		ID: 99, PlanID: 2, Status: migrationexecution.ExecutionPending,
		ExecutionKind:         migrationexecution.ExecutionKindRecovery,
		RecoveryOfExecutionID: &parentID,
		Operations: []migrationexecution.Operation{{
			ExecutionID: 99, OperationID: 1, Type: "CREATE_TABLE",
			Table: "customers", Status: migrationexecution.OperationPending,
		}},
	}
	repo := &recoveryTestExecutionRepository{source: source, recovery: recovery}
	svc := NewMigrationExecutionService(
		&recoveryTestPlanRepository{plan: newRecoveryTestPlan()},
		repo,
		&recoveryTestDatabaseProvider{db: db},
	)

	_, err := svc.RecoverExisting(context.Background(), recovery.ID)
	if err == nil {
		t.Fatal("expected lock contention error")
	}
	if recovery.Status != migrationexecution.ExecutionCancelled {
		t.Fatalf("recovery status = %q, want CANCELLED", recovery.Status)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
