package repository

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
)

func TestRestoreExpectedDefinitionFieldOrder(t *testing.T) {
	expected := mysqlclient.Table{
		Name:      "customers",
		Type:      "BASE TABLE",
		Engine:    "InnoDB",
		Charset:   "utf8mb4",
		Collation: "utf8mb4_0900_ai_ci",
	}

	originalJSON, err := json.Marshal(expected)
	if err != nil {
		t.Fatalf("marshal expected table: %v", err)
	}

	// Simulate a JSON representation whose object keys have been reordered.
	var genericDefinition any
	if err := json.Unmarshal(originalJSON, &genericDefinition); err != nil {
		t.Fatalf("unmarshal expected table: %v", err)
	}

	reorderedJSON, err := json.Marshal(genericDefinition)
	if err != nil {
		t.Fatalf("marshal reordered table: %v", err)
	}

	if bytes.Equal(originalJSON, reorderedJSON) {
		t.Fatal("test setup failed: JSON field order was not changed")
	}

	plan := migrationplan.Plan{
		Operations: []migrationplan.Operation{
			{
				ID:                 1,
				Type:               "CREATE_TABLE",
				Table:              "customers",
				ExpectedDefinition: reorderedJSON,
			},
		},
	}

	if err := restoreExpectedDefinitionFieldOrder(&plan); err != nil {
		t.Fatalf("restore expected definition: %v", err)
	}

	if !bytes.Equal(
		plan.Operations[0].ExpectedDefinition,
		originalJSON,
	) {
		t.Fatalf(
			"expected definition was not restored\nexpected: %s\nactual:   %s",
			originalJSON,
			plan.Operations[0].ExpectedDefinition,
		)
	}
}
