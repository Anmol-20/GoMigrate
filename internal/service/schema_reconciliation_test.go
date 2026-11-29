package service

import (
	"encoding/json"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
)

func definitionJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()

	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal expected definition: %v", err)
	}

	return data
}

func TestReconcileCreateTable(t *testing.T) {
	expected := mysqlclient.Table{
		Name:      "customers",
		Type:      "BASE TABLE",
		Engine:    "InnoDB",
		Charset:   "utf8mb4",
		Collation: "utf8mb4_0900_ai_ci",
		Columns: []mysqlclient.Column{
			{
				Name:       "id",
				ColumnType: "bigint",
				Nullable:   false,
				Extra:      "auto_increment",
			},
			{
				Name:       "name",
				ColumnType: "varchar(100)",
				Nullable:   false,
			},
		},
		Indexes: []mysqlclient.Index{
			{
				Name:    "PRIMARY",
				Unique:  true,
				Primary: true,
				Type:    "BTREE",
				Columns: []string{"id"},
			},
		},
	}

	tests := []struct {
		name   string
		actual mysqlclient.Table
		want   string
	}{
		{
			name:   "matching table",
			actual: expected,
			want:   findingPresent,
		},
		{
			name: "different engine",
			actual: func() mysqlclient.Table {
				table := expected
				table.Engine = "MyISAM"
				return table
			}(),
			want: findingMismatch,
		},
		{
			name: "missing column",
			actual: func() mysqlclient.Table {
				table := expected
				table.Columns = table.Columns[:1]
				return table
			}(),
			want: findingMismatch,
		},
		{
			name: "different index",
			actual: func() mysqlclient.Table {
				table := expected
				table.Indexes = nil
				return table
			}(),
			want: findingMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := migrationplan.Operation{
				ID:                 1,
				Type:               "CREATE_TABLE",
				Table:              "customers",
				ExpectedDefinition: definitionJSON(t, expected),
			}

			schema := &mysqlclient.Schema{
				Tables: []mysqlclient.Table{tt.actual},
			}

			got := reconcileOperation(op, schema, "COMPLETED")

			if got.SchemaFinding != tt.want {
				t.Fatalf(
					"finding = %q, want %q; explanation: %s",
					got.SchemaFinding,
					tt.want,
					got.Explanation,
				)
			}
		})
	}
}

func TestReconcileColumnOperations(t *testing.T) {
	expected := mysqlclient.Column{
		Name:       "email",
		ColumnType: "varchar(255)",
		Nullable:   true,
	}

	tests := []struct {
		name   string
		opType string
		actual []mysqlclient.Column
		want   string
	}{
		{
			name:   "ADD_COLUMN present",
			opType: "ADD_COLUMN",
			actual: []mysqlclient.Column{expected},
			want:   findingPresent,
		},
		{
			name:   "MODIFY_COLUMN present",
			opType: "MODIFY_COLUMN",
			actual: []mysqlclient.Column{expected},
			want:   findingPresent,
		},
		{
			name:   "column missing",
			opType: "ADD_COLUMN",
			actual: nil,
			want:   findingMissing,
		},
		{
			name:   "column type mismatch",
			opType: "MODIFY_COLUMN",
			actual: []mysqlclient.Column{
				{
					Name:       "email",
					ColumnType: "varchar(100)",
					Nullable:   true,
				},
			},
			want: findingMismatch,
		},
		{
			name:   "column nullability mismatch",
			opType: "ADD_COLUMN",
			actual: []mysqlclient.Column{
				{
					Name:       "email",
					ColumnType: "varchar(255)",
					Nullable:   false,
				},
			},
			want: findingMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := migrationplan.Operation{
				ID:                 1,
				Type:               tt.opType,
				Table:              "customers",
				ExpectedDefinition: definitionJSON(t, expected),
			}

			schema := &mysqlclient.Schema{
				Tables: []mysqlclient.Table{
					{
						Name:    "customers",
						Columns: tt.actual,
					},
				},
			}

			got := reconcileOperation(op, schema, "COMPLETED")

			if got.SchemaFinding != tt.want {
				t.Fatalf(
					"finding = %q, want %q; explanation: %s",
					got.SchemaFinding,
					tt.want,
					got.Explanation,
				)
			}
		})
	}
}

func TestReconcileIndex(t *testing.T) {
	expected := mysqlclient.Index{
		Name:   "idx_email",
		Unique: true,
		Type:   "BTREE",
		Parts: []mysqlclient.IndexPart{
			{
				Column: "email",
				Order:  "ASC",
			},
		},
	}

	tests := []struct {
		name  string
		index []mysqlclient.Index
		want  string
	}{
		{
			name:  "matching index",
			index: []mysqlclient.Index{expected},
			want:  findingPresent,
		},
		{
			name:  "missing index",
			index: nil,
			want:  findingMissing,
		},
		{
			name: "wrong uniqueness",
			index: []mysqlclient.Index{
				{
					Name:   "idx_email",
					Unique: false,
					Type:   "BTREE",
					Parts:  expected.Parts,
				},
			},
			want: findingMismatch,
		},
		{
			name: "wrong indexed column",
			index: []mysqlclient.Index{
				{
					Name:   "idx_email",
					Unique: true,
					Type:   "BTREE",
					Parts: []mysqlclient.IndexPart{
						{Column: "name", Order: "ASC"},
					},
				},
			},
			want: findingMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := migrationplan.Operation{
				ID:                 1,
				Type:               "ADD_INDEX",
				Table:              "customers",
				ExpectedDefinition: definitionJSON(t, expected),
			}

			schema := &mysqlclient.Schema{
				Tables: []mysqlclient.Table{
					{
						Name:    "customers",
						Indexes: tt.index,
					},
				},
			}

			got := reconcileOperation(op, schema, "COMPLETED")

			if got.SchemaFinding != tt.want {
				t.Fatalf(
					"finding = %q, want %q; explanation: %s",
					got.SchemaFinding,
					tt.want,
					got.Explanation,
				)
			}
		})
	}
}

func TestReconcileForeignKey(t *testing.T) {
	expected := mysqlclient.ForeignKey{
		Name:              "fk_orders_customers",
		Columns:           []string{"customer_id"},
		ReferencedTable:   "customers",
		ReferencedColumns: []string{"id"},
		UpdateRule:        "NO ACTION",
		DeleteRule:        "NO ACTION",
	}

	tests := []struct {
		name string
		fks  []mysqlclient.ForeignKey
		want string
	}{
		{
			name: "matching foreign key",
			fks:  []mysqlclient.ForeignKey{expected},
			want: findingPresent,
		},
		{
			name: "missing foreign key",
			fks:  nil,
			want: findingMissing,
		},
		{
			name: "different referenced table",
			fks: []mysqlclient.ForeignKey{
				{
					Name:              expected.Name,
					Columns:           expected.Columns,
					ReferencedTable:   "other_customers",
					ReferencedColumns: expected.ReferencedColumns,
					UpdateRule:        expected.UpdateRule,
					DeleteRule:        expected.DeleteRule,
				},
			},
			want: findingMismatch,
		},
		{
			name: "different delete rule",
			fks: []mysqlclient.ForeignKey{
				{
					Name:              expected.Name,
					Columns:           expected.Columns,
					ReferencedTable:   expected.ReferencedTable,
					ReferencedColumns: expected.ReferencedColumns,
					UpdateRule:        expected.UpdateRule,
					DeleteRule:        "CASCADE",
				},
			},
			want: findingMismatch,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := migrationplan.Operation{
				ID:                 1,
				Type:               "ADD_FOREIGN_KEY",
				Table:              "orders",
				ExpectedDefinition: definitionJSON(t, expected),
			}

			schema := &mysqlclient.Schema{
				Tables: []mysqlclient.Table{
					{
						Name:        "orders",
						ForeignKeys: tt.fks,
					},
				},
			}

			got := reconcileOperation(op, schema, "COMPLETED")

			if got.SchemaFinding != tt.want {
				t.Fatalf(
					"finding = %q, want %q; explanation: %s",
					got.SchemaFinding,
					tt.want,
					got.Explanation,
				)
			}
		})
	}
}

func TestReconcileLegacyOperationIsAmbiguous(t *testing.T) {
	op := migrationplan.Operation{
		ID:    1,
		Type:  "CREATE_TABLE",
		Table: "customers",
		SQL:   "CREATE TABLE customers (id BIGINT)",
	}

	schema := &mysqlclient.Schema{
		Tables: []mysqlclient.Table{
			{Name: "customers"},
		},
	}

	got := reconcileOperation(op, schema, "COMPLETED")

	if got.SchemaFinding != findingAmbiguous {
		t.Fatalf(
			"finding = %q, want %q",
			got.SchemaFinding,
			findingAmbiguous,
		)
	}
}

func TestReconcileMissingTable(t *testing.T) {
	op := migrationplan.Operation{
		ID:                 1,
		Type:               "CREATE_TABLE",
		Table:              "customers",
		ExpectedDefinition: definitionJSON(t, mysqlclient.Table{Name: "customers"}),
	}

	schema := &mysqlclient.Schema{}

	got := reconcileOperation(op, schema, "COMPLETED")

	if got.SchemaFinding != findingMissing {
		t.Fatalf(
			"finding = %q, want %q",
			got.SchemaFinding,
			findingMissing,
		)
	}
}

func TestReconcileNonCreateOperationWithMissingTableIsAmbiguous(t *testing.T) {
	tests := []struct {
		name               string
		operationType      string
		expectedDefinition any
	}{
		{
			name:          "ADD_COLUMN",
			operationType: "ADD_COLUMN",
			expectedDefinition: mysqlclient.Column{
				Name:       "email",
				ColumnType: "varchar(255)",
				Nullable:   true,
			},
		},
		{
			name:          "ADD_INDEX",
			operationType: "ADD_INDEX",
			expectedDefinition: mysqlclient.Index{
				Name:   "idx_email",
				Unique: false,
				Type:   "BTREE",
				Columns: []string{
					"email",
				},
			},
		},
		{
			name:          "ADD_FOREIGN_KEY",
			operationType: "ADD_FOREIGN_KEY",
			expectedDefinition: mysqlclient.ForeignKey{
				Name:              "fk_orders_customers",
				Columns:           []string{"customer_id"},
				ReferencedTable:   "customers",
				ReferencedColumns: []string{"id"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			op := migrationplan.Operation{
				ID:                 1,
				Type:               tt.operationType,
				Table:              "customers",
				ExpectedDefinition: definitionJSON(t, tt.expectedDefinition),
			}

			schema := &mysqlclient.Schema{}

			got := reconcileOperation(op, schema, "FAILED")

			if got.SchemaFinding != findingAmbiguous {
				t.Fatalf(
					"finding = %q, want %q; explanation: %s",
					got.SchemaFinding,
					findingAmbiguous,
					got.Explanation,
				)
			}
		})
	}
}
