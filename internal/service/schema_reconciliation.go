package service

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Anmol-20/gomigrate/internal/migrationplan"
	"github.com/Anmol-20/gomigrate/internal/mysqlclient"
)

const (
	findingPresent   = "PRESENT"
	findingMissing   = "MISSING"
	findingMismatch  = "MISMATCH"
	findingAmbiguous = "AMBIGUOUS"
)

func reconcileOperation(
	op migrationplan.Operation,
	schema *mysqlclient.Schema,
	recordedStatus string,
) OperationReconciliation {
	result := OperationReconciliation{
		OperationID:    op.ID,
		Type:           op.Type,
		Table:          op.Table,
		RecordedStatus: recordedStatus,
		SchemaFinding:  findingAmbiguous,
		Explanation:    "The expected definition could not be verified.",
	}

	if schema == nil {
		result.Explanation = "Actual schema information is unavailable."
		return result
	}

	if len(op.ExpectedDefinition) == 0 {
		result.Explanation = "This is a legacy plan without a stored expected definition. Full verification is unavailable."
		return result
	}

	switch op.Type {
	case "CREATE_TABLE":
		var expected mysqlclient.Table

		if err := json.Unmarshal(op.ExpectedDefinition, &expected); err != nil {
			result.Explanation = "Could not decode the expected table definition."
			return result
		}

		actual := findTable(schema, op.Table)
		if actual == nil {
			result.SchemaFinding = findingMissing
			result.Explanation = "The table does not exist in the validation database."
			return result
		}

		if reason := compareTableDefinitions(expected, *actual); reason != "" {
			result.SchemaFinding = findingMismatch
			result.Explanation = reason
			return result
		}

		result.SchemaFinding = findingPresent
		result.Explanation = "The table definition matches the persisted expected definition."

	case "ADD_COLUMN", "MODIFY_COLUMN":
		var expected mysqlclient.Column

		if err := json.Unmarshal(op.ExpectedDefinition, &expected); err != nil {
			result.Explanation = "Could not decode the expected column definition."
			return result
		}

		actualTable := findTable(schema, op.Table)
		if actualTable == nil {
			result.SchemaFinding = findingAmbiguous
			result.Explanation = "The parent table does not exist. This operation cannot be safely applied without first establishing the table."
			return result
		}

		actual := findColumn(actualTable, expected.Name)
		if actual == nil {
			result.SchemaFinding = findingMissing
			result.Explanation = fmt.Sprintf("Column %q does not exist.", expected.Name)
			return result
		}

		if !columnsMatch(expected, *actual) {
			result.SchemaFinding = findingMismatch
			result.Explanation = fmt.Sprintf(
				"Column %q exists, but its definition differs from the expected definition.",
				expected.Name,
			)
			return result
		}

		result.SchemaFinding = findingPresent
		result.Explanation = fmt.Sprintf(
			"Column %q matches the expected definition.",
			expected.Name,
		)

	case "ADD_INDEX":
		var expected mysqlclient.Index

		if err := json.Unmarshal(op.ExpectedDefinition, &expected); err != nil {
			result.Explanation = "Could not decode the expected index definition."
			return result
		}

		actualTable := findTable(schema, op.Table)
		if actualTable == nil {
			result.SchemaFinding = findingAmbiguous
			result.Explanation = "The parent table does not exist. This operation cannot be safely applied without first establishing the table."
			return result
		}

		actual := findIndex(actualTable, expected.Name)
		if actual == nil {
			result.SchemaFinding = findingMissing
			result.Explanation = fmt.Sprintf("Index %q does not exist.", expected.Name)
			return result
		}

		if !indexesMatch(expected, *actual) {
			result.SchemaFinding = findingMismatch
			result.Explanation = fmt.Sprintf(
				"Index %q exists, but its definition differs from the expected definition.",
				expected.Name,
			)
			return result
		}

		result.SchemaFinding = findingPresent
		result.Explanation = fmt.Sprintf(
			"Index %q matches the expected definition.",
			expected.Name,
		)

	case "ADD_FOREIGN_KEY":
		var expected mysqlclient.ForeignKey

		if err := json.Unmarshal(op.ExpectedDefinition, &expected); err != nil {
			result.Explanation = "Could not decode the expected foreign-key definition."
			return result
		}

		actualTable := findTable(schema, op.Table)
		if actualTable == nil {
			result.SchemaFinding = findingAmbiguous
			result.Explanation = "The parent table does not exist. This operation cannot be safely applied without first establishing the table."
			return result
		}

		actual := findForeignKey(actualTable, expected.Name)
		if actual == nil {
			result.SchemaFinding = findingMissing
			result.Explanation = fmt.Sprintf(
				"Foreign key %q does not exist.",
				expected.Name,
			)
			return result
		}

		if !foreignKeysMatch(expected, *actual) {
			result.SchemaFinding = findingMismatch
			result.Explanation = fmt.Sprintf(
				"Foreign key %q exists, but its definition differs from the expected definition.",
				expected.Name,
			)
			return result
		}

		result.SchemaFinding = findingPresent
		result.Explanation = fmt.Sprintf(
			"Foreign key %q matches the expected definition.",
			expected.Name,
		)

	default:
		result.Explanation = "Unsupported operation type."
	}

	return result
}

func findTable(schema *mysqlclient.Schema, name string) *mysqlclient.Table {
	for i := range schema.Tables {
		if strings.EqualFold(schema.Tables[i].Name, name) {
			return &schema.Tables[i]
		}
	}
	return nil
}

func findColumn(table *mysqlclient.Table, name string) *mysqlclient.Column {
	for i := range table.Columns {
		if strings.EqualFold(table.Columns[i].Name, name) {
			return &table.Columns[i]
		}
	}
	return nil
}

func findIndex(table *mysqlclient.Table, name string) *mysqlclient.Index {
	for i := range table.Indexes {
		if strings.EqualFold(table.Indexes[i].Name, name) {
			return &table.Indexes[i]
		}
	}
	return nil
}

func findForeignKey(
	table *mysqlclient.Table,
	name string,
) *mysqlclient.ForeignKey {
	for i := range table.ForeignKeys {
		if strings.EqualFold(table.ForeignKeys[i].Name, name) {
			return &table.ForeignKeys[i]
		}
	}
	return nil
}

func compareTableDefinitions(
	expected mysqlclient.Table,
	actual mysqlclient.Table,
) string {
	if !strings.EqualFold(expected.Type, actual.Type) {
		return "Table type differs."
	}

	if !strings.EqualFold(expected.Engine, actual.Engine) {
		return "Table storage engine differs."
	}

	if !strings.EqualFold(expected.Charset, actual.Charset) {
		return "Table character set differs."
	}

	if !strings.EqualFold(expected.Collation, actual.Collation) {
		return "Table collation differs."
	}

	if len(expected.Columns) != len(actual.Columns) {
		return "Table column count differs."
	}

	for _, expectedColumn := range expected.Columns {
		actualColumn := findColumn(&actual, expectedColumn.Name)

		if actualColumn == nil {
			return fmt.Sprintf("Expected column %q is missing.", expectedColumn.Name)
		}

		if !columnsMatch(expectedColumn, *actualColumn) {
			return fmt.Sprintf("Column %q has a different definition.", expectedColumn.Name)
		}
	}

	if len(expected.Indexes) != len(actual.Indexes) {
		return "Table index count differs."
	}

	for _, expectedIndex := range expected.Indexes {
		actualIndex := findIndex(&actual, expectedIndex.Name)

		if actualIndex == nil {
			return fmt.Sprintf("Expected index %q is missing.", expectedIndex.Name)
		}

		if !indexesMatch(expectedIndex, *actualIndex) {
			return fmt.Sprintf("Index %q has a different definition.", expectedIndex.Name)
		}
	}

	// Foreign keys are created by separate ADD_FOREIGN_KEY operations.
	// They are intentionally excluded from CREATE_TABLE comparison.

	return ""
}

func columnsMatch(expected, actual mysqlclient.Column) bool {
	if !strings.EqualFold(expected.Name, actual.Name) {
		return false
	}

	if !strings.EqualFold(
		strings.TrimSpace(expected.ColumnType),
		strings.TrimSpace(actual.ColumnType),
	) {
		return false
	}

	if expected.Nullable != actual.Nullable {
		return false
	}

	if normalizeDefault(expected.DefaultValue) != normalizeDefault(actual.DefaultValue) {
		return false
	}

	return normalizeColumnExtra(expected.Extra) ==
		normalizeColumnExtra(actual.Extra)
}

func normalizeDefault(value *string) string {
	if value == nil {
		return "<nil>"
	}

	result := strings.ToUpper(strings.TrimSpace(*value))

	if strings.HasSuffix(result, "()") {
		result = strings.TrimSuffix(result, "()")
	}

	return result
}

func normalizeColumnExtra(value string) string {
	value = strings.ToLower(strings.Join(strings.Fields(value), " "))

	var attributes []string

	if strings.Contains(value, "auto_increment") {
		attributes = append(attributes, "auto_increment")
	}

	if strings.Contains(value, "on update current_timestamp") {
		attributes = append(attributes, "on update current_timestamp")
	}

	return strings.Join(attributes, "|")
}

func indexesMatch(expected, actual mysqlclient.Index) bool {
	if !strings.EqualFold(expected.Name, actual.Name) {
		return false
	}

	if expected.Unique != actual.Unique ||
		expected.Primary != actual.Primary {
		return false
	}

	if normalizeIndexType(expected.Type) != normalizeIndexType(actual.Type) {
		return false
	}

	expectedParts := indexParts(expected)
	actualParts := indexParts(actual)

	if len(expectedParts) != len(actualParts) {
		return false
	}

	for i := range expectedParts {
		a := expectedParts[i]
		b := actualParts[i]

		if !strings.EqualFold(a.Column, b.Column) {
			return false
		}

		if normalizeExpression(a.Expression) != normalizeExpression(b.Expression) {
			return false
		}

		if a.PrefixLength != b.PrefixLength {
			return false
		}

		if normalizeIndexOrder(a.Order) != normalizeIndexOrder(b.Order) {
			return false
		}
	}

	return true
}

func indexParts(index mysqlclient.Index) []mysqlclient.IndexPart {
	if len(index.Parts) > 0 {
		return index.Parts
	}

	parts := make([]mysqlclient.IndexPart, 0, len(index.Columns))
	for _, column := range index.Columns {
		parts = append(parts, mysqlclient.IndexPart{Column: column})
	}

	return parts
}

func normalizeIndexType(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		return "BTREE"
	}
	return value
}

func normalizeIndexOrder(value string) string {
	value = strings.ToUpper(strings.TrimSpace(value))
	if value == "" {
		return "ASC"
	}
	return value
}

func normalizeExpression(value string) string {
	return strings.ToUpper(strings.Join(strings.Fields(value), ""))
}

func foreignKeysMatch(expected, actual mysqlclient.ForeignKey) bool {
	if !strings.EqualFold(expected.Name, actual.Name) {
		return false
	}

	if !strings.EqualFold(expected.ReferencedTable, actual.ReferencedTable) {
		return false
	}

	if !equalIdentifiers(foreignKeyColumns(expected), foreignKeyColumns(actual)) {
		return false
	}

	if !equalIdentifiers(
		foreignKeyReferencedColumns(expected),
		foreignKeyReferencedColumns(actual),
	) {
		return false
	}

	if normalizeRule(expected.UpdateRule) != normalizeRule(actual.UpdateRule) {
		return false
	}

	if normalizeRule(expected.DeleteRule) != normalizeRule(actual.DeleteRule) {
		return false
	}

	return true
}

func foreignKeyColumns(fk mysqlclient.ForeignKey) []string {
	if len(fk.Columns) > 0 {
		return fk.Columns
	}
	if fk.Column != "" {
		return []string{fk.Column}
	}
	return nil
}

func foreignKeyReferencedColumns(fk mysqlclient.ForeignKey) []string {
	if len(fk.ReferencedColumns) > 0 {
		return fk.ReferencedColumns
	}
	if fk.ReferencedColumn != "" {
		return []string{fk.ReferencedColumn}
	}
	return nil
}

func equalIdentifiers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}

	return true
}

func normalizeRule(value string) string {
	return strings.ToUpper(strings.TrimSpace(value))
}
