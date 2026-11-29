package service

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/joho/godotenv"

	"github.com/Anmol-20/gomigrate/internal/config"
	"github.com/Anmol-20/gomigrate/internal/database"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
	"github.com/Anmol-20/gomigrate/internal/repository"
	"github.com/Anmol-20/gomigrate/internal/security"
)

func TestMySQLSchemaReconciliationIntegration(t *testing.T) {
	// This test must never run as part of ordinary unit tests.
	if os.Getenv("GOMIGRATE_INTEGRATION") != "1" {
		t.Skip("set GOMIGRATE_INTEGRATION=1 to run MySQL integration tests")
	}

	// Load the project's root .env file.
	if err := godotenv.Load("../../.env"); err != nil {
		t.Fatalf("load project .env: %v", err)
	}

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("load configuration: %v", err)
	}

	ctx, cancel := context.WithTimeout(
		context.Background(),
		45*time.Second,
	)
	defer cancel()

	// Connect to the metadata database.
	metadataDB, err := database.NewMySQL(cfg)
	if err != nil {
		t.Fatalf("connect to metadata database: %v", err)
	}
	defer metadataDB.Close()

	encryptor, err := security.NewEncryptor(cfg.EncryptionKey)
	if err != nil {
		t.Fatalf("initialize encryptor: %v", err)
	}

	// Reuse the existing repositories and connection service.
	connectionRepo := repository.NewMySQLConnectionRepository(metadataDB)
	connectionService := NewConnectionService(
		connectionRepo,
		encryptor,
	)

	planRepo := repository.NewMySQLMigrationPlanRepository(metadataDB)

	// Use Plan 2 by default. It contains persisted expected definitions
	// and has not been executed.
	planID := int64(2)

	if configuredID := os.Getenv("GOMIGRATE_TEST_PLAN_ID"); configuredID != "" {
		parsedID, parseErr := strconv.ParseInt(configuredID, 10, 64)
		if parseErr != nil || parsedID <= 0 {
			t.Fatalf(
				"invalid GOMIGRATE_TEST_PLAN_ID %q",
				configuredID,
			)
		}
		planID = parsedID
	}

	// Load the persisted plan, including checksum verification.
	plan, err := planRepo.GetByID(ctx, planID)
	if err != nil {
		t.Fatalf("load persisted migration plan %d: %v", planID, err)
	}

	if len(plan.Operations) == 0 {
		t.Fatal("migration plan contains no operations")
	}

	// Reuse the production connection path. This overrides the selected
	// database with gomigrate_execution_test.
	validationDB, err := connectionService.OpenValidationDatabase(
		ctx,
		plan.TargetConnectionID,
	)
	if err != nil {
		t.Fatalf("open isolated execution database: %v", err)
	}
	defer validationDB.Close()

	// Explicitly verify the database before inspecting its schema.
	var selectedDatabase string
	if err := validationDB.QueryRowContext(
		ctx,
		"SELECT DATABASE()",
	).Scan(&selectedDatabase); err != nil {
		t.Fatalf("verify selected database: %v", err)
	}

	if selectedDatabase != ExecutionDatabaseName {
		t.Fatalf(
			"unsafe database selected: got %q, expected %q",
			selectedDatabase,
			ExecutionDatabaseName,
		)
	}

	// Discover the actual schema using the existing read-only discovery code.
	schema, err := mysqlclient.DiscoverSchema(ctx, validationDB)
	if err != nil {
		t.Fatalf("discover validation database schema: %v", err)
	}

	if schema.Database != ExecutionDatabaseName {
		t.Fatalf(
			"schema discovery returned database %q, expected %q",
			schema.Database,
			ExecutionDatabaseName,
		)
	}

	t.Logf("Connected to isolated database: %s", schema.Database)
	t.Logf("Loaded migration plan: %d", plan.ID)
	t.Logf("Operations to reconcile: %d", len(plan.Operations))

	// Compare every persisted operation against the live schema.
	for _, operation := range plan.Operations {
		t.Run(
			fmt.Sprintf(
				"operation_%d_%s_%s",
				operation.ID,
				operation.Type,
				operation.Table,
			),
			func(t *testing.T) {
				result := reconcileOperation(
					operation,
					schema,
					"INTEGRATION_TEST",
				)

				t.Logf(
					"Operation %d | Type: %s | Table: %s | Finding: %s",
					result.OperationID,
					result.Type,
					result.Table,
					result.SchemaFinding,
				)

				if result.SchemaFinding != findingPresent {
					t.Errorf(
						"expected PRESENT, got %s: %s",
						result.SchemaFinding,
						result.Explanation,
					)
				}

				if len(operation.ExpectedDefinition) == 0 {
					t.Errorf(
						"operation %d has no persisted expected definition",
						operation.ID,
					)
				}
			},
		)
	}
}
