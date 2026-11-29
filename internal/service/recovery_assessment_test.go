package service

import (
	"testing"
)

func equalIntSlices(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func TestBuildRecoveryAssessment(t *testing.T) {
	tests := []struct {
		name            string
		operations      []OperationReconciliation
		wantEligible    bool
		wantPresentIDs  []int
		wantMissingIDs  []int
		wantBlockingIDs []int
	}{
		{
			name: "present and missing operations are eligible",
			operations: []OperationReconciliation{
				{
					OperationID:   1,
					SchemaFinding: findingPresent,
				},
				{
					OperationID:   2,
					SchemaFinding: findingMissing,
				},
				{
					OperationID:   3,
					SchemaFinding: findingMissing,
				},
			},
			wantEligible:   true,
			wantPresentIDs: []int{1},
			wantMissingIDs: []int{2, 3},
		},
		{
			name: "all operations present does not require recovery",
			operations: []OperationReconciliation{
				{
					OperationID:   1,
					SchemaFinding: findingPresent,
				},
				{
					OperationID:   2,
					SchemaFinding: findingPresent,
				},
			},
			wantEligible:   false,
			wantPresentIDs: []int{1, 2},
		},
		{
			name: "mismatch blocks recovery",
			operations: []OperationReconciliation{
				{
					OperationID:   1,
					SchemaFinding: findingMissing,
				},
				{
					OperationID:   2,
					SchemaFinding: findingMismatch,
				},
			},
			wantEligible:    false,
			wantMissingIDs:  []int{1},
			wantBlockingIDs: []int{2},
		},
		{
			name: "ambiguous blocks recovery",
			operations: []OperationReconciliation{
				{
					OperationID:   1,
					SchemaFinding: findingPresent,
				},
				{
					OperationID:   2,
					SchemaFinding: findingAmbiguous,
				},
			},
			wantEligible:    false,
			wantPresentIDs:  []int{1},
			wantBlockingIDs: []int{2},
		},
		{
			name: "unknown finding blocks recovery",
			operations: []OperationReconciliation{
				{
					OperationID:   1,
					SchemaFinding: "UNRECOGNIZED",
				},
			},
			wantEligible:    false,
			wantBlockingIDs: []int{1},
		},
		{
			name:           "empty operation list is not eligible",
			operations:     nil,
			wantEligible:   false,
			wantPresentIDs: nil,
			wantMissingIDs: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &ReconciliationReport{
				ExecutionID:        10,
				PlanID:             2,
				ValidationDatabase: ExecutionDatabaseName,
				ExecutionStatus:    "FAILED",
				Operations:         tt.operations,
			}

			got := buildRecoveryAssessment(report)

			if got.Eligible != tt.wantEligible {
				t.Errorf(
					"Eligible = %v, want %v",
					got.Eligible,
					tt.wantEligible,
				)
			}

			if !equalIntSlices(got.AlreadyPresentOperationIDs, tt.wantPresentIDs) {
				t.Errorf(
					"AlreadyPresentOperationIDs = %v, want %v",
					got.AlreadyPresentOperationIDs,
					tt.wantPresentIDs,
				)
			}

			if !equalIntSlices(got.MissingOperationIDs, tt.wantMissingIDs) {
				t.Errorf(
					"MissingOperationIDs = %v, want %v",
					got.MissingOperationIDs,
					tt.wantMissingIDs,
				)
			}

			blockingIDs := make([]int, 0, len(got.BlockingOperations))
			for _, operation := range got.BlockingOperations {
				blockingIDs = append(blockingIDs, operation.OperationID)
			}

			if !equalIntSlices(blockingIDs, tt.wantBlockingIDs) {
				t.Errorf(
					"Blocking operation IDs = %v, want %v",
					blockingIDs,
					tt.wantBlockingIDs,
				)
			}

			if got.SourceExecutionID != 10 {
				t.Errorf(
					"SourceExecutionID = %d, want 10",
					got.SourceExecutionID,
				)
			}

			if got.PlanID != 2 {
				t.Errorf("PlanID = %d, want 2", got.PlanID)
			}

			if got.Reason == "" {
				t.Error("assessment reason must not be empty")
			}
		})
	}
}
