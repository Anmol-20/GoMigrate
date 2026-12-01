package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
	sqlmock "github.com/DATA-DOG/go-sqlmock"
)

type queuedServicePlanRepo struct{ plan *migrationplan.Plan }

func (r *queuedServicePlanRepo) GetByID(_ context.Context, id int64) (*migrationplan.Plan, error) {
	if r.plan == nil || r.plan.ID != id {
		return nil, sql.ErrNoRows
	}
	return r.plan, nil
}

type queuedServiceExecutionRepo struct {
	source          *migrationexecution.Execution
	createdInitial  int
	createdRecovery int
}

func (r *queuedServiceExecutionRepo) Create(context.Context, *migrationexecution.Execution) error {
	return errors.New("unexpected synchronous Create")
}
func (r *queuedServiceExecutionRepo) CreateRecovery(context.Context, *migrationexecution.Execution) error {
	return errors.New("unexpected synchronous CreateRecovery")
}
func (r *queuedServiceExecutionRepo) CreateQueued(_ context.Context, execution *migrationexecution.Execution) error {
	r.createdInitial++
	execution.ID = 501
	execution.Status = migrationexecution.ExecutionPending
	return nil
}
func (r *queuedServiceExecutionRepo) CreateRecoveryQueued(_ context.Context, execution *migrationexecution.Execution) error {
	r.createdRecovery++
	execution.ID = 502
	execution.Status = migrationexecution.ExecutionPending
	return nil
}
func (r *queuedServiceExecutionRepo) GetByID(_ context.Context, id int64) (*migrationexecution.Execution, error) {
	if r.source != nil && r.source.ID == id {
		copy := *r.source
		return &copy, nil
	}
	return nil, sql.ErrNoRows
}
func (r *queuedServiceExecutionRepo) TransitionExecution(context.Context, int64, string, string, string) error {
	return errors.New("unexpected execution transition")
}
func (r *queuedServiceExecutionRepo) TransitionOperation(context.Context, int64, int, string, string, string) error {
	return errors.New("unexpected operation transition")
}
func (r *queuedServiceExecutionRepo) ListStaleRunning(context.Context, int) ([]migrationexecution.Execution, error) {
	return nil, nil
}

type queuedServiceDBProvider struct{ db *sql.DB }

func (p *queuedServiceDBProvider) OpenValidationDatabase(context.Context, int64) (*sql.DB, error) {
	return p.db, nil
}

func TestQueueExecutionCreatesPendingDurableExecution(t *testing.T) {
	plan := &migrationplan.Plan{
		ID: 9, SourceConnectionID: 1, TargetConnectionID: 3,
		SourceDatabase: "source_db", TargetDatabase: "target_db",
	}
	repo := &queuedServiceExecutionRepo{}
	svc := NewMigrationExecutionService(
		&queuedServicePlanRepo{plan: plan}, repo, &queuedServiceDBProvider{},
	)

	execution, err := svc.QueueExecution(context.Background(), 9)
	if err != nil {
		t.Fatalf("QueueExecution returned error: %v", err)
	}
	if execution.ID != 501 || execution.Status != migrationexecution.ExecutionPending {
		t.Fatalf("unexpected queued execution: %+v", execution)
	}
	if repo.createdInitial != 1 || repo.createdRecovery != 0 {
		t.Fatalf("queued creation counts: initial=%d recovery=%d", repo.createdInitial, repo.createdRecovery)
	}
}

func TestQueueExecutionRejectsRepositoryWithoutQueueSupport(t *testing.T) {
	plan := &migrationplan.Plan{
		ID: 9, SourceConnectionID: 1, TargetConnectionID: 3,
		SourceDatabase: "source_db", TargetDatabase: "target_db",
	}
	// A repository implementing only the legacy synchronous contract cannot
	// accidentally make the HTTP API run synchronously.
	repo := &legacyOnlyExecutionRepo{}
	svc := NewMigrationExecutionService(
		&queuedServicePlanRepo{plan: plan}, repo, &queuedServiceDBProvider{},
	)

	_, err := svc.QueueExecution(context.Background(), 9)
	if !errors.Is(err, ErrQueueUnavailable) {
		t.Fatalf("error = %v, want ErrQueueUnavailable", err)
	}
}

type legacyOnlyExecutionRepo struct{}

func (*legacyOnlyExecutionRepo) Create(context.Context, *migrationexecution.Execution) error {
	return nil
}
func (*legacyOnlyExecutionRepo) CreateRecovery(context.Context, *migrationexecution.Execution) error {
	return nil
}
func (*legacyOnlyExecutionRepo) GetByID(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, sql.ErrNoRows
}
func (*legacyOnlyExecutionRepo) TransitionExecution(context.Context, int64, string, string, string) error {
	return nil
}
func (*legacyOnlyExecutionRepo) TransitionOperation(context.Context, int64, int, string, string, string) error {
	return nil
}
func (*legacyOnlyExecutionRepo) ListStaleRunning(context.Context, int) ([]migrationexecution.Execution, error) {
	return nil, nil
}

func TestQueueRecoveryCreatesPendingLinkedRecoveryAfterAssessment(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow(ExecutionDatabaseName))
	// DiscoverSchema independently records the selected database on its result.
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow(ExecutionDatabaseName))
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "table_type", "engine", "table_collation", "character_set_name",
		}))

	expectedTable := mysqlclient.Table{
		Name: "customers", Type: "BASE TABLE", Engine: "InnoDB",
		Charset: "utf8mb4", Collation: "utf8mb4_0900_ai_ci",
		Columns: []mysqlclient.Column{}, Indexes: []mysqlclient.Index{},
	}
	expected, err := json.Marshal(expectedTable)
	if err != nil {
		t.Fatalf("marshal expected table: %v", err)
	}
	plan := &migrationplan.Plan{
		ID: 2, SourceConnectionID: 1, TargetConnectionID: 3,
		SourceDatabase: "source_db", TargetDatabase: "target_db",
		Operations: []migrationplan.Operation{{
			ID: 1, Type: "CREATE_TABLE", Table: "customers",
			SQL:                "CREATE TABLE `customers` (`id` BIGINT NOT NULL)",
			RiskLevel:          migrationplan.RiskMedium,
			ExpectedDefinition: expected,
		}},
	}
	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &queuedServiceExecutionRepo{source: source}
	svc := NewMigrationExecutionService(
		&queuedServicePlanRepo{plan: plan}, repo, &queuedServiceDBProvider{db: db},
	)

	recovery, err := svc.QueueRecovery(context.Background(), source.ID)
	if err != nil {
		t.Fatalf("QueueRecovery returned error: %v", err)
	}
	if recovery.ID != 502 || recovery.Status != migrationexecution.ExecutionPending {
		t.Fatalf("unexpected queued recovery: %+v", recovery)
	}
	if recovery.ExecutionKind != migrationexecution.ExecutionKindRecovery ||
		recovery.RecoveryOfExecutionID == nil || *recovery.RecoveryOfExecutionID != source.ID {
		t.Fatalf("recovery lineage not preserved: %+v", recovery)
	}
	if repo.createdRecovery != 1 || repo.createdInitial != 0 {
		t.Fatalf("queued creation counts: initial=%d recovery=%d", repo.createdInitial, repo.createdRecovery)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}

func TestQueueRecoveryDoesNotCreateJobWhenAssessmentIsBlocked(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create sqlmock: %v", err)
	}
	defer db.Close()

	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow(ExecutionDatabaseName))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow(ExecutionDatabaseName))
	mock.ExpectQuery("(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name").
		WillReturnRows(sqlmock.NewRows([]string{
			"table_name", "table_type", "engine", "table_collation", "character_set_name",
		}))

	expected, err := json.Marshal(mysqlclient.Column{
		Name: "email", DataType: "varchar", ColumnType: "varchar(255)", Nullable: true,
	})
	if err != nil {
		t.Fatalf("marshal expected column: %v", err)
	}
	plan := &migrationplan.Plan{
		ID: 2, SourceConnectionID: 1, TargetConnectionID: 3,
		SourceDatabase: "source_db", TargetDatabase: "target_db",
		Operations: []migrationplan.Operation{{
			ID: 1, Type: "ADD_COLUMN", Table: "customers",
			SQL:       "ALTER TABLE `customers` ADD COLUMN `email` VARCHAR(255) NULL",
			RiskLevel: migrationplan.RiskMedium, ExpectedDefinition: expected,
		}},
	}
	source := &migrationexecution.Execution{
		ID: 10, PlanID: 2, Status: migrationexecution.ExecutionFailed,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	repo := &queuedServiceExecutionRepo{source: source}
	svc := NewMigrationExecutionService(
		&queuedServicePlanRepo{plan: plan}, repo, &queuedServiceDBProvider{db: db},
	)

	_, err = svc.QueueRecovery(context.Background(), source.ID)
	if !errors.Is(err, migrationexecution.ErrRecoveryBlocked) {
		t.Fatalf("error = %v, want ErrRecoveryBlocked", err)
	}
	if repo.createdRecovery != 0 {
		t.Fatalf("created recovery executions = %d, want 0", repo.createdRecovery)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
