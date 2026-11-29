package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
	"github.com/DATA-DOG/go-sqlmock"
)

// ---- Test doubles ----

type assessmentExecutionRepository struct {
	records  []*migrationexecution.Execution
	getErr   error
	getCalls int
}

func (r *assessmentExecutionRepository) Create(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return nil
}

func (r *assessmentExecutionRepository) CreateRecovery(
	ctx context.Context,
	execution *migrationexecution.Execution,
) error {
	return fmt.Errorf("unexpected recovery creation in this test")
}

func (r *assessmentExecutionRepository) GetByID(
	ctx context.Context,
	id int64,
) (*migrationexecution.Execution, error) {
	r.getCalls++

	if r.getErr != nil {
		return nil, r.getErr
	}

	if len(r.records) == 0 {
		return nil, errors.New("no execution records configured")
	}

	index := r.getCalls - 1
	if index >= len(r.records) {
		index = len(r.records) - 1
	}

	return r.records[index], nil
}

func (r *assessmentExecutionRepository) TransitionExecution(
	ctx context.Context,
	id int64,
	from, to, message string,
) error {
	return nil
}

func (r *assessmentExecutionRepository) TransitionOperation(
	ctx context.Context,
	executionID int64,
	operationID int,
	from, to, message string,
) error {
	return nil
}

func (r *assessmentExecutionRepository) ListStaleRunning(
	ctx context.Context,
	olderThanMinutes int,
) ([]migrationexecution.Execution, error) {
	return nil, nil
}

type assessmentPlanRepository struct {
	plan *migrationplan.Plan
	err  error
}

func (r *assessmentPlanRepository) GetByID(
	ctx context.Context,
	id int64,
) (*migrationplan.Plan, error) {
	if r.err != nil {
		return nil, r.err
	}

	return r.plan, nil
}

type assessmentDatabaseProvider struct {
	db    *sql.DB
	err   error
	calls int
}

func (p *assessmentDatabaseProvider) OpenValidationDatabase(
	ctx context.Context,
	targetConnectionID int64,
) (*sql.DB, error) {
	p.calls++

	if p.err != nil {
		return nil, p.err
	}

	return p.db, nil
}

// ---- Test helpers ----

func newFailedAssessmentSource() *migrationexecution.Execution {
	return &migrationexecution.Execution{
		ID:                    10,
		PlanID:                2,
		Status:                migrationexecution.ExecutionFailed,
		ExecutionKind:         migrationexecution.ExecutionKindInitial,
		RecoveryOfExecutionID: nil,
	}
}

func newAssessmentPlan(operation migrationplan.Operation) *migrationplan.Plan {
	return &migrationplan.Plan{
		ID:                 2,
		SourceConnectionID: 1,
		TargetConnectionID: 3,
		SourceDatabase:     "source_db",
		TargetDatabase:     "target_db",
		Operations:         []migrationplan.Operation{operation},
	}
}

func newCreateTableOperation() migrationplan.Operation {
	expectedTable := mysqlclient.Table{
		Name:      "customers",
		Type:      "BASE TABLE",
		Engine:    "InnoDB",
		Charset:   "utf8mb4",
		Collation: "utf8mb4_0900_ai_ci",
		Columns:   []mysqlclient.Column{},
		Indexes:   []mysqlclient.Index{},
	}

	expectedDefinition, err := json.Marshal(expectedTable)
	if err != nil {
		panic(err)
	}

	return migrationplan.Operation{
		ID:                 1,
		Type:               "CREATE_TABLE",
		Table:              "customers",
		Description:        "Create customers table",
		SQL:                "CREATE TABLE `customers` (`id` BIGINT NOT NULL)",
		RiskLevel:          "MEDIUM",
		ExpectedDefinition: expectedDefinition,
	}
}

func newAssessmentSQLMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("create SQL mock: %v", err)
	}

	t.Cleanup(func() {
		_ = db.Close()
	})

	return db, mock
}

func expectDatabaseSelection(mock sqlmock.Sqlmock, database string) {
	mock.ExpectQuery(regexp.QuoteMeta("SELECT DATABASE()")).
		WillReturnRows(
			sqlmock.NewRows([]string{"DATABASE()"}).AddRow(database),
		)
}

func expectEmptySchema(mock sqlmock.Sqlmock) {
	// First call: ReconcileExecution verifies the selected database.
	expectDatabaseSelection(mock, ExecutionDatabaseName)

	// Second call: DiscoverSchema retrieves the database name.
	expectDatabaseSelection(mock, ExecutionDatabaseName)

	mock.ExpectQuery(
		"(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name",
	).WillReturnRows(
		sqlmock.NewRows([]string{
			"table_name",
			"table_type",
			"engine",
			"table_collation",
			"character_set_name",
		}),
	)
}

func expectSchemaWithCustomersTable(mock sqlmock.Sqlmock) {
	// First call: ReconcileExecution verifies the selected database.
	expectDatabaseSelection(mock, ExecutionDatabaseName)

	// Second call: DiscoverSchema retrieves the database name.
	expectDatabaseSelection(mock, ExecutionDatabaseName)

	mock.ExpectQuery(
		"(?s)SELECT\\s+t\\.table_name,.*FROM information_schema\\.tables.*ORDER BY t\\.table_name",
	).WillReturnRows(
		sqlmock.NewRows([]string{
			"table_name",
			"table_type",
			"engine",
			"table_collation",
			"character_set_name",
		}).AddRow(
			"customers",
			"BASE TABLE",
			"MyISAM",
			"utf8mb4_0900_ai_ci",
			"utf8mb4",
		),
	)

	mock.ExpectQuery(
		"(?s)SELECT\\s+column_name,.*FROM information_schema\\.columns.*table_name = \\?",
	).WithArgs("customers").WillReturnRows(
		sqlmock.NewRows([]string{
			"column_name",
			"data_type",
			"column_type",
			"is_nullable",
			"column_default",
			"column_key",
			"extra",
			"ordinal_position",
		}),
	)

	mock.ExpectQuery(
		"(?s)SELECT\\s+index_name,.*FROM information_schema\\.statistics.*table_name = \\?",
	).WithArgs("customers").WillReturnRows(
		sqlmock.NewRows([]string{
			"index_name",
			"non_unique",
			"column_name",
			"expression",
			"sub_part",
			"collation",
			"index_type",
		}),
	)

	mock.ExpectQuery(
		"(?s)SELECT\\s+kcu\\.constraint_name,.*FROM information_schema\\.key_column_usage.*table_name = \\?",
	).WithArgs("customers").WillReturnRows(
		sqlmock.NewRows([]string{
			"constraint_name",
			"column_name",
			"referenced_table_name",
			"referenced_column_name",
			"update_rule",
			"delete_rule",
		}),
	)
}

func newAssessmentService(
	executionRepo *assessmentExecutionRepository,
	planRepo *assessmentPlanRepository,
	provider *assessmentDatabaseProvider,
) *MigrationExecutionService {
	return NewMigrationExecutionService(
		planRepo,
		executionRepo,
		provider,
	)
}

// ---- Tests ----

func TestAssessRecoveryEligibleWhenOperationsAreMissing(t *testing.T) {
	db, mock := newAssessmentSQLMock(t)
	expectEmptySchema(mock)

	executionRepo := &assessmentExecutionRepository{
		records: []*migrationexecution.Execution{
			newFailedAssessmentSource(),
			newFailedAssessmentSource(),
		},
	}

	planRepo := &assessmentPlanRepository{
		plan: newAssessmentPlan(newCreateTableOperation()),
	}

	provider := &assessmentDatabaseProvider{db: db}

	service := newAssessmentService(executionRepo, planRepo, provider)

	got, err := service.AssessRecovery(context.Background(), 10)
	if err != nil {
		t.Fatalf("AssessRecovery() error = %v", err)
	}

	if !got.Eligible {
		t.Fatalf("Eligible = false, want true; reason: %s", got.Reason)
	}

	if got.SourceExecutionID != 10 {
		t.Errorf("SourceExecutionID = %d, want 10", got.SourceExecutionID)
	}

	if got.PlanID != 2 {
		t.Errorf("PlanID = %d, want 2", got.PlanID)
	}

	if got.ValidationDatabase != ExecutionDatabaseName {
		t.Errorf(
			"ValidationDatabase = %q, want %q",
			got.ValidationDatabase,
			ExecutionDatabaseName,
		)
	}

	if !equalIntSlices(got.MissingOperationIDs, []int{1}) {
		t.Errorf(
			"MissingOperationIDs = %v, want [1]",
			got.MissingOperationIDs,
		)
	}

	if len(got.AlreadyPresentOperationIDs) != 0 {
		t.Errorf(
			"AlreadyPresentOperationIDs = %v, want empty",
			got.AlreadyPresentOperationIDs,
		)
	}

	if len(got.BlockingOperations) != 0 {
		t.Errorf(
			"BlockingOperations = %v, want empty",
			got.BlockingOperations,
		)
	}

	if provider.calls != 1 {
		t.Errorf("database provider calls = %d, want 1", provider.calls)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet SQL expectations: %v", err)
	}
}

func TestAssessRecoveryMismatchBlocksRecovery(t *testing.T) {
	db, mock := newAssessmentSQLMock(t)
	expectSchemaWithCustomersTable(mock)

	executionRepo := &assessmentExecutionRepository{
		records: []*migrationexecution.Execution{
			newFailedAssessmentSource(),
			newFailedAssessmentSource(),
		},
	}

	planRepo := &assessmentPlanRepository{
		plan: newAssessmentPlan(newCreateTableOperation()),
	}

	provider := &assessmentDatabaseProvider{db: db}

	service := newAssessmentService(executionRepo, planRepo, provider)

	got, err := service.AssessRecovery(context.Background(), 10)
	if err != nil {
		t.Fatalf("AssessRecovery() error = %v", err)
	}

	if got.Eligible {
		t.Fatal("Eligible = true, want false because the table definition mismatches")
	}

	if len(got.BlockingOperations) != 1 {
		t.Fatalf(
			"BlockingOperations length = %d, want 1",
			len(got.BlockingOperations),
		)
	}

	if got.BlockingOperations[0].SchemaFinding != findingMismatch {
		t.Errorf(
			"SchemaFinding = %q, want %q",
			got.BlockingOperations[0].SchemaFinding,
			findingMismatch,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet SQL expectations: %v", err)
	}
}

func TestAssessRecoveryAmbiguousOperationBlocksRecovery(t *testing.T) {
	db, mock := newAssessmentSQLMock(t)
	expectEmptySchema(mock)

	legacyOperation := migrationplan.Operation{
		ID:          1,
		Type:        "ADD_COLUMN",
		Table:       "customers",
		Description: "Legacy operation without expected definition",
		SQL:         "ALTER TABLE `customers` ADD COLUMN `age` INT",
		RiskLevel:   "MEDIUM",
	}

	executionRepo := &assessmentExecutionRepository{
		records: []*migrationexecution.Execution{
			newFailedAssessmentSource(),
			newFailedAssessmentSource(),
		},
	}

	planRepo := &assessmentPlanRepository{
		plan: newAssessmentPlan(legacyOperation),
	}

	provider := &assessmentDatabaseProvider{db: db}

	service := newAssessmentService(executionRepo, planRepo, provider)

	got, err := service.AssessRecovery(context.Background(), 10)
	if err != nil {
		t.Fatalf("AssessRecovery() error = %v", err)
	}

	if got.Eligible {
		t.Fatal("Eligible = true, want false for an ambiguous operation")
	}

	if len(got.BlockingOperations) != 1 {
		t.Fatalf(
			"BlockingOperations length = %d, want 1",
			len(got.BlockingOperations),
		)
	}

	if got.BlockingOperations[0].SchemaFinding != findingAmbiguous {
		t.Errorf(
			"SchemaFinding = %q, want %q",
			got.BlockingOperations[0].SchemaFinding,
			findingAmbiguous,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet SQL expectations: %v", err)
	}
}

func TestAssessRecoveryRejectsInvalidSourcesBeforeDatabaseAccess(t *testing.T) {
	tests := []struct {
		name   string
		source *migrationexecution.Execution
	}{
		{
			name: "completed execution",
			source: func() *migrationexecution.Execution {
				e := newFailedAssessmentSource()
				e.Status = migrationexecution.ExecutionCompleted
				return e
			}(),
		},
		{
			name: "running execution",
			source: func() *migrationexecution.Execution {
				e := newFailedAssessmentSource()
				e.Status = migrationexecution.ExecutionRunning
				return e
			}(),
		},
		{
			name: "invalid execution kind",
			source: func() *migrationexecution.Execution {
				e := newFailedAssessmentSource()
				e.ExecutionKind = "UNKNOWN"
				return e
			}(),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			executionRepo := &assessmentExecutionRepository{
				records: []*migrationexecution.Execution{tt.source},
			}

			provider := &assessmentDatabaseProvider{}

			service := newAssessmentService(
				executionRepo,
				&assessmentPlanRepository{},
				provider,
			)

			got, err := service.AssessRecovery(context.Background(), 10)

			if err == nil {
				t.Fatal("AssessRecovery() error = nil, want an error")
			}

			if got != nil {
				t.Errorf("AssessRecovery() result = %+v, want nil", got)
			}

			if provider.calls != 0 {
				t.Errorf(
					"database provider calls = %d, want 0",
					provider.calls,
				)
			}
		})
	}
}

func TestAssessRecoveryRejectsInvalidSourceExecutionID(t *testing.T) {
	executionRepo := &assessmentExecutionRepository{}
	provider := &assessmentDatabaseProvider{}

	service := newAssessmentService(
		executionRepo,
		&assessmentPlanRepository{},
		provider,
	)

	_, err := service.AssessRecovery(context.Background(), 0)
	if err == nil {
		t.Fatal("AssessRecovery() error = nil, want validation error")
	}

	if executionRepo.getCalls != 0 {
		t.Errorf(
			"execution repository calls = %d, want 0",
			executionRepo.getCalls,
		)
	}

	if provider.calls != 0 {
		t.Errorf("database provider calls = %d, want 0", provider.calls)
	}
}

func TestAssessRecoveryPropagatesSourceLoadError(t *testing.T) {
	expectedErr := errors.New("metadata database unavailable")

	executionRepo := &assessmentExecutionRepository{
		getErr: expectedErr,
	}

	provider := &assessmentDatabaseProvider{}

	service := newAssessmentService(
		executionRepo,
		&assessmentPlanRepository{},
		provider,
	)

	_, err := service.AssessRecovery(context.Background(), 10)

	if err == nil {
		t.Fatal("AssessRecovery() error = nil, want source load error")
	}

	if !errors.Is(err, expectedErr) {
		t.Errorf("error = %v, want wrapped error %v", err, expectedErr)
	}

	if provider.calls != 0 {
		t.Errorf("database provider calls = %d, want 0", provider.calls)
	}
}

func TestAssessRecoveryPropagatesDatabaseOpenError(t *testing.T) {
	expectedErr := errors.New("validation database unavailable")

	executionRepo := &assessmentExecutionRepository{
		records: []*migrationexecution.Execution{
			newFailedAssessmentSource(),
			newFailedAssessmentSource(),
		},
	}

	planRepo := &assessmentPlanRepository{
		plan: newAssessmentPlan(newCreateTableOperation()),
	}

	provider := &assessmentDatabaseProvider{
		err: expectedErr,
	}

	service := newAssessmentService(executionRepo, planRepo, provider)

	_, err := service.AssessRecovery(context.Background(), 10)

	if err == nil {
		t.Fatal("AssessRecovery() error = nil, want database open error")
	}

	if !errors.Is(err, expectedErr) {
		t.Errorf("error = %v, want wrapped error %v", err, expectedErr)
	}

	if provider.calls != 1 {
		t.Errorf("database provider calls = %d, want 1", provider.calls)
	}
}

func TestAssessRecoveryRejectsStatusChangeDuringAssessment(t *testing.T) {
	db, mock := newAssessmentSQLMock(t)
	expectEmptySchema(mock)

	completedSource := newFailedAssessmentSource()
	completedSource.Status = migrationexecution.ExecutionCompleted

	executionRepo := &assessmentExecutionRepository{
		records: []*migrationexecution.Execution{
			newFailedAssessmentSource(),
			completedSource,
		},
	}

	planRepo := &assessmentPlanRepository{
		plan: newAssessmentPlan(newCreateTableOperation()),
	}

	provider := &assessmentDatabaseProvider{db: db}

	service := newAssessmentService(executionRepo, planRepo, provider)

	_, err := service.AssessRecovery(context.Background(), 10)

	if err == nil {
		t.Fatal("AssessRecovery() error = nil, want status-change error")
	}

	if !errors.Is(err, migrationexecution.ErrRecoveryNotAllowed) {
		t.Errorf(
			"error = %v, want ErrRecoveryNotAllowed",
			err,
		)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unmet SQL expectations: %v", err)
	}
}
