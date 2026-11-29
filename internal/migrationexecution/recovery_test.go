package migrationexecution

import (
	"errors"
	"testing"
)

func TestValidateExecutionKind(t *testing.T) {
	recoveryID := int64(10)

	tests := []struct {
		name       string
		kind       string
		recoveryOf *int64
		wantErr    bool
	}{
		{
			name:    "valid initial execution",
			kind:    ExecutionKindInitial,
			wantErr: false,
		},
		{
			name:       "valid recovery execution",
			kind:       ExecutionKindRecovery,
			recoveryOf: &recoveryID,
			wantErr:    false,
		},
		{
			name:       "initial execution with recovery reference",
			kind:       ExecutionKindInitial,
			recoveryOf: &recoveryID,
			wantErr:    true,
		},
		{
			name:    "recovery without source execution",
			kind:    ExecutionKindRecovery,
			wantErr: true,
		},
		{
			name:    "unsupported execution kind",
			kind:    "RETRY",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateExecutionKind(tt.kind, tt.recoveryOf)

			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}

			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantErr && !errors.Is(err, ErrInvalidExecutionKind) {
				t.Fatalf("expected ErrInvalidExecutionKind, got %v", err)
			}
		})
	}
}

func TestValidateRecoverySource(t *testing.T) {
	previousRecoveryID := int64(5)

	tests := []struct {
		name    string
		source  *Execution
		planID  int64
		wantErr bool
	}{
		{
			name: "failed initial execution",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionFailed,
				ExecutionKind: ExecutionKindInitial,
			},
			planID: 2,
		},
		{
			name: "failed recovery execution",
			source: &Execution{
				ID:                    11,
				PlanID:                2,
				Status:                ExecutionFailed,
				ExecutionKind:         ExecutionKindRecovery,
				RecoveryOfExecutionID: &previousRecoveryID,
			},
			planID: 2,
		},
		{
			name: "completed execution",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionCompleted,
				ExecutionKind: ExecutionKindInitial,
			},
			planID:  2,
			wantErr: true,
		},
		{
			name: "running execution",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionRunning,
				ExecutionKind: ExecutionKindInitial,
			},
			planID:  2,
			wantErr: true,
		},
		{
			name: "cancelled execution",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionCancelled,
				ExecutionKind: ExecutionKindInitial,
			},
			planID:  2,
			wantErr: true,
		},
		{
			name: "different plan",
			source: &Execution{
				ID:            10,
				PlanID:        3,
				Status:        ExecutionFailed,
				ExecutionKind: ExecutionKindInitial,
			},
			planID:  2,
			wantErr: true,
		},
		{
			name:    "nil source",
			source:  nil,
			planID:  2,
			wantErr: true,
		},
		{
			name: "invalid source metadata",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionFailed,
				ExecutionKind: ExecutionKindRecovery,
			},
			planID:  2,
			wantErr: true,
		},
		{
			name: "invalid plan ID",
			source: &Execution{
				ID:            10,
				PlanID:        2,
				Status:        ExecutionFailed,
				ExecutionKind: ExecutionKindInitial,
			},
			planID:  0,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRecoverySource(tt.source, tt.planID)

			if tt.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}

			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tt.wantErr && !errors.Is(err, ErrRecoveryNotAllowed) {
				t.Fatalf("expected ErrRecoveryNotAllowed, got %v", err)
			}
		})
	}
}
