package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/joho/godotenv"

	"github.com/Anmol-20/gomigrate/internal/config"
	"github.com/Anmol-20/gomigrate/internal/database"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
	"github.com/Anmol-20/gomigrate/internal/repository"
	"github.com/Anmol-20/gomigrate/internal/security"
)

// TestMySQLRecoveryIntegration exercises a real partial execution and recovery
// against the dedicated gomigrate_execution_test database. It is deliberately
// excluded from the normal test suite and requires GOMIGRATE_INTEGRATION=1.
func TestMySQLRecoveryIntegration(t *testing.T) {
	if os.Getenv("GOMIGRATE_INTEGRATION") != "1" {
		t.Skip("set GOMIGRATE_INTEGRATION=1 to run MySQL recovery integration tests")
	}

	if err := godotenv.Load("../../.env"); err != nil {
		t.Fatalf("load project .env: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}
	if cfg.DBName != "gomigrate" {
		t.Fatalf("refusing integration test: metadata DB_NAME is %q, expected %q", cfg.DBName, "gomigrate")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	metadataDB, err := database.NewMySQL(cfg)
	if err != nil {
		t.Fatalf("connect to metadata database: %v", err)
	}
	t.Cleanup(func() { _ = metadataDB.Close() })

	sourceConnectionID := integrationConnectionID(t, "GOMIGRATE_TEST_SOURCE_CONNECTION_ID", 1)
	targetConnectionID := integrationConnectionID(t, "GOMIGRATE_TEST_TARGET_CONNECTION_ID", 3)
	if sourceConnectionID == targetConnectionID {
		t.Fatal("source and target connection IDs must be different")
	}

	encryptor, err := security.NewEncryptor(cfg.EncryptionKey)
	if err != nil {
		t.Fatalf("initialize encryptor: %v", err)
	}
	connectionRepo := repository.NewMySQLConnectionRepository(metadataDB)
	connectionService := NewConnectionService(connectionRepo, encryptor)
	planRepo := repository.NewMySQLMigrationPlanRepository(metadataDB)
	executionRepo := repository.NewMySQLMigrationExecutionRepository(metadataDB)

	validationDB, err := connectionService.OpenValidationDatabase(ctx, targetConnectionID)
	if err != nil {
		t.Fatalf("open dedicated validation database: %v", err)
	}
	defer validationDB.Close()

	var selectedDatabase string
	if err := validationDB.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&selectedDatabase); err != nil {
		t.Fatalf("verify validation database: %v", err)
	}
	if selectedDatabase != ExecutionDatabaseName {
		t.Fatalf("refusing integration test against database %q", selectedDatabase)
	}

	suffix := fmt.Sprintf("%d", time.Now().UTC().UnixNano())
	parentTable := "gm_recovery_" + suffix + "_parent"
	childTable := "gm_recovery_" + suffix + "_child"

	plan := newLiveRecoveryPlan(sourceConnectionID, targetConnectionID, parentTable, childTable)
	var sourceExecutionID int64
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()

		// Drop only the two uniquely named fixture tables from the verified
		// execution database. No pre-existing table is addressed.
		cleanupDB, openErr := connectionService.OpenValidationDatabase(cleanupCtx, targetConnectionID)
		if openErr != nil {
			t.Errorf("cleanup: open validation database: %v", openErr)
		} else {
			for _, tableName := range []string{childTable, parentTable} {
				query := fmt.Sprintf("DROP TABLE IF EXISTS `%s`", tableName)
				if _, dropErr := cleanupDB.ExecContext(cleanupCtx, query); dropErr != nil {
					t.Errorf("cleanup: drop fixture table %s: %v", tableName, dropErr)
				}
			}
			_ = cleanupDB.Close()
		}

		if plan.ID == 0 {
			return
		}

		// Remove recovery children before their source because the recovery
		// lineage foreign key intentionally uses ON DELETE RESTRICT.
		rows, queryErr := metadataDB.QueryContext(cleanupCtx,
			`SELECT id FROM migration_executions WHERE plan_id = ? AND execution_kind = 'RECOVERY'`, plan.ID)
		if queryErr != nil {
			t.Errorf("cleanup: list recovery executions: %v", queryErr)
		} else {
			var recoveryIDs []int64
			for rows.Next() {
				var id int64
				if scanErr := rows.Scan(&id); scanErr != nil {
					t.Errorf("cleanup: scan recovery execution ID: %v", scanErr)
					break
				}
				recoveryIDs = append(recoveryIDs, id)
			}
			if rowsErr := rows.Err(); rowsErr != nil {
				t.Errorf("cleanup: iterate recovery execution IDs: %v", rowsErr)
			}
			_ = rows.Close()
			for _, id := range recoveryIDs {
				if _, deleteErr := metadataDB.ExecContext(cleanupCtx, `DELETE FROM migration_executions WHERE id = ?`, id); deleteErr != nil {
					t.Errorf("cleanup: delete recovery execution %d: %v", id, deleteErr)
				}
			}
		}

		if _, deleteErr := metadataDB.ExecContext(cleanupCtx,
			`DELETE FROM migration_plan_execution_claims WHERE plan_id = ?`, plan.ID); deleteErr != nil {
			t.Errorf("cleanup: delete plan execution claim: %v", deleteErr)
		}
		if sourceExecutionID > 0 {
			if _, deleteErr := metadataDB.ExecContext(cleanupCtx,
				`DELETE FROM migration_executions WHERE id = ?`, sourceExecutionID); deleteErr != nil {
				t.Errorf("cleanup: delete source execution: %v", deleteErr)
			}
		}
		if _, deleteErr := metadataDB.ExecContext(cleanupCtx,
			`DELETE FROM migration_plans WHERE id = ?`, plan.ID); deleteErr != nil {
			t.Errorf("cleanup: delete integration migration plan: %v", deleteErr)
		}
	})

	if err := planRepo.Create(ctx, plan); err != nil {
		t.Fatalf("persist integration migration plan: %v", err)
	}

	// Create the initial execution record and simulate a real partial run:
	// operation 1's DDL succeeds, while operation 2 fails before its DDL.
	sourceExecution := &migrationexecution.Execution{
		PlanID:        plan.ID,
		ExecutionKind: migrationexecution.ExecutionKindInitial,
	}
	if err := executionRepo.Create(ctx, sourceExecution); err != nil {
		t.Fatalf("create initial execution fixture: %v", err)
	}
	sourceExecutionID = sourceExecution.ID

	if err := executionRepo.TransitionExecution(ctx, sourceExecution.ID,
		migrationexecution.ExecutionPending, migrationexecution.ExecutionRunning, ""); err != nil {
		t.Fatalf("start initial execution fixture: %v", err)
	}
	if err := executionRepo.TransitionOperation(ctx, sourceExecution.ID, 1,
		migrationexecution.OperationPending, migrationexecution.OperationRunning, ""); err != nil {
		t.Fatalf("start first source operation: %v", err)
	}
	if _, err := validationDB.ExecContext(ctx, plan.Operations[0].SQL); err != nil {
		t.Fatalf("execute first source DDL: %v", err)
	}
	if err := executionRepo.TransitionOperation(ctx, sourceExecution.ID, 1,
		migrationexecution.OperationRunning, migrationexecution.OperationCompleted, ""); err != nil {
		t.Fatalf("complete first source operation: %v", err)
	}
	if err := executionRepo.TransitionOperation(ctx, sourceExecution.ID, 2,
		migrationexecution.OperationPending, migrationexecution.OperationRunning, ""); err != nil {
		t.Fatalf("start second source operation: %v", err)
	}
	if err := executionRepo.TransitionOperation(ctx, sourceExecution.ID, 2,
		migrationexecution.OperationRunning, migrationexecution.OperationFailed,
		"integration fixture: simulated interruption before executing second DDL"); err != nil {
		t.Fatalf("fail second source operation: %v", err)
	}
	if err := executionRepo.TransitionExecution(ctx, sourceExecution.ID,
		migrationexecution.ExecutionRunning, migrationexecution.ExecutionFailed,
		"integration fixture: simulated partial execution"); err != nil {
		t.Fatalf("fail initial execution fixture: %v", err)
	}

	// First exercise the live, read-only assessment. It must identify exactly
	// one existing operation and one missing operation without creating a
	// recovery execution.
	recoveryService := NewMigrationExecutionService(planRepo, executionRepo, connectionService)
	assessment, err := recoveryService.AssessRecovery(ctx, sourceExecution.ID)
	if err != nil {
		t.Fatalf("assess partial execution: %v", err)
	}
	if !assessment.Eligible || len(assessment.AlreadyPresentOperationIDs) != 1 ||
		assessment.AlreadyPresentOperationIDs[0] != 1 ||
		len(assessment.MissingOperationIDs) != 1 || assessment.MissingOperationIDs[0] != 2 ||
		len(assessment.BlockingOperations) != 0 {
		t.Fatalf("unexpected live recovery assessment: %+v", assessment)
	}

	// Hold the same server-side advisory lock from a separate MySQL session.
	// A competing recovery request must fail before creating a recovery row.
	lockConn, err := validationDB.Conn(ctx)
	if err != nil {
		t.Fatalf("open advisory-lock holder connection: %v", err)
	}
	const validationLockName = "gomigrate:execution:gomigrate_execution_test"
	var heldLock sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", validationLockName).Scan(&heldLock); err != nil {
		_ = lockConn.Close()
		t.Fatalf("acquire integration advisory lock: %v", err)
	}
	if !heldLock.Valid || heldLock.Int64 != 1 {
		_ = lockConn.Close()
		t.Fatalf("integration test could not acquire advisory lock: %+v", heldLock)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			var released sql.NullInt64
			_ = lockConn.QueryRowContext(context.Background(), "SELECT RELEASE_LOCK(?)", validationLockName).Scan(&released)
		}
		_ = lockConn.Close()
	}()

	if _, busyErr := recoveryService.Recover(ctx, sourceExecution.ID); busyErr == nil ||
		!strings.Contains(busyErr.Error(), "validation database is busy") {
		t.Fatalf("competing recovery error = %v, want validation database busy", busyErr)
	}
	var recoveryCount int
	if err := metadataDB.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM migration_executions WHERE plan_id = ? AND execution_kind = 'RECOVERY'`,
		plan.ID,
	).Scan(&recoveryCount); err != nil {
		t.Fatalf("count recovery records after lock contention: %v", err)
	}
	if recoveryCount != 0 {
		t.Fatalf("lock contention created %d recovery record(s), want zero", recoveryCount)
	}
	var releasedLock sql.NullInt64
	if err := lockConn.QueryRowContext(ctx, "SELECT RELEASE_LOCK(?)", validationLockName).Scan(&releasedLock); err != nil {
		t.Fatalf("release integration advisory lock: %v", err)
	}
	if !releasedLock.Valid || releasedLock.Int64 != 1 {
		t.Fatalf("integration advisory lock release result = %+v, want 1", releasedLock)
	}
	lockReleased = true

	// Run the production recovery service. It must reconcile the live schema,
	// skip the already-created parent table, and create only the child table.
	recovery, err := recoveryService.Recover(ctx, sourceExecution.ID)
	if err != nil {
		t.Fatalf("recover partial execution: %v", err)
	}
	if recovery.Status != migrationexecution.ExecutionCompleted {
		t.Fatalf("recovery status = %q, want %q; error=%s", recovery.Status, migrationexecution.ExecutionCompleted, recovery.ErrorMessage)
	}
	if recovery.ExecutionKind != migrationexecution.ExecutionKindRecovery {
		t.Fatalf("execution kind = %q, want RECOVERY", recovery.ExecutionKind)
	}
	if recovery.RecoveryOfExecutionID == nil || *recovery.RecoveryOfExecutionID != sourceExecution.ID {
		t.Fatalf("recovery lineage does not point to source execution %d: %+v", sourceExecution.ID, recovery.RecoveryOfExecutionID)
	}

	operationStatuses := make(map[int]string, len(recovery.Operations))
	for _, operation := range recovery.Operations {
		operationStatuses[operation.OperationID] = operation.Status
	}
	if operationStatuses[1] != migrationexecution.OperationSkipped {
		t.Fatalf("already-present operation 1 status = %q, want SKIPPED", operationStatuses[1])
	}
	if operationStatuses[2] != migrationexecution.OperationCompleted {
		t.Fatalf("missing operation 2 status = %q, want COMPLETED", operationStatuses[2])
	}

	// Confirm the original failed execution and its history were preserved.
	original, err := executionRepo.GetByID(ctx, sourceExecution.ID)
	if err != nil {
		t.Fatalf("reload original execution: %v", err)
	}
	if original.Status != migrationexecution.ExecutionFailed {
		t.Fatalf("original execution status changed to %q", original.Status)
	}
	if len(original.Operations) != 2 ||
		original.Operations[0].Status != migrationexecution.OperationCompleted ||
		original.Operations[1].Status != migrationexecution.OperationFailed {
		t.Fatalf("original operation history was not preserved: %+v", original.Operations)
	}

	// Finally, discover the real MySQL schema and verify both plan operations
	// now reconcile as PRESENT.
	actualSchema, err := mysqlclient.DiscoverSchema(ctx, validationDB)
	if err != nil {
		t.Fatalf("discover schema after recovery: %v", err)
	}
	for _, operation := range plan.Operations {
		finding := reconcileOperation(operation, actualSchema, "INTEGRATION_TEST")
		if finding.SchemaFinding != findingPresent {
			t.Errorf("operation %d finding = %s, want PRESENT: %s", operation.ID, finding.SchemaFinding, finding.Explanation)
		}
	}

	t.Logf("Recovered plan %d: source execution %d -> recovery execution %d", plan.ID, sourceExecution.ID, recovery.ID)
	t.Logf("Operation 1: SKIPPED (already present); operation 2: COMPLETED (executed during recovery)")
}

func integrationConnectionID(t *testing.T, environmentName string, fallback int64) int64 {
	t.Helper()
	raw := os.Getenv(environmentName)
	if raw == "" {
		return fallback
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		t.Fatalf("%s must be a positive integer", environmentName)
	}
	return value
}

func newLiveRecoveryPlan(sourceConnectionID, targetConnectionID int64, parentTable, childTable string) *migrationplan.Plan {
	makeTable := func(name string) mysqlclient.Table {
		return mysqlclient.Table{
			Name:      name,
			Type:      "BASE TABLE",
			Engine:    "InnoDB",
			Charset:   "utf8mb4",
			Collation: "utf8mb4_0900_ai_ci",
			Columns: []mysqlclient.Column{{
				Name:            "id",
				DataType:        "bigint",
				ColumnType:      "bigint",
				Nullable:        false,
				Key:             "",
				Extra:           "",
				OrdinalPosition: 1,
			}},
			Indexes:     []mysqlclient.Index{},
			ForeignKeys: []mysqlclient.ForeignKey{},
		}
	}

	makeOperation := func(id int, tableName string) migrationplan.Operation {
		expected := makeTable(tableName)
		definition := integrationMustJSON(expected)
		return migrationplan.Operation{
			ID:                 id,
			Type:               "CREATE_TABLE",
			Table:              tableName,
			Description:        "Create isolated recovery integration table " + tableName,
			SQL:                fmt.Sprintf("CREATE TABLE `%s` (`id` BIGINT NOT NULL) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_ai_ci", tableName),
			RiskLevel:          migrationplan.RiskMedium,
			ExpectedDefinition: definition,
		}
	}

	return &migrationplan.Plan{
		SourceConnectionID: sourceConnectionID,
		TargetConnectionID: targetConnectionID,
		SourceDatabase:     "source_db",
		TargetDatabase:     "target_db",
		Operations: []migrationplan.Operation{
			makeOperation(1, parentTable),
			makeOperation(2, childTable),
		},
		Warnings: []string{},
		Summary: migrationplan.PlanSummary{
			TotalOperations:      2,
			MediumRiskOperations: 2,
		},
	}
}

func integrationMustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return data
}
