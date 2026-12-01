package service

import (
	"context"
	"strings"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/migrationplan"
)

func TestExecuteExistingRejectsRecoveryExecution(t *testing.T) {
	repo := &recoveryTestExecutionRepository{
		source: &migrationexecution.Execution{
			ID: 41, PlanID: 2, Status: migrationexecution.ExecutionPending,
			ExecutionKind: migrationexecution.ExecutionKindRecovery,
		},
	}
	svc := NewMigrationExecutionService(repoPlanForExistingTest(), repo, &recoveryTestDatabaseProvider{})

	_, err := svc.ExecuteExisting(context.Background(), 41)
	if err == nil || !strings.Contains(err.Error(), "not an INITIAL execution") {
		t.Fatalf("expected INITIAL-kind validation error, got %v", err)
	}
	if repo.createdRecovery {
		t.Fatal("ExecuteExisting must not create a recovery execution")
	}
}

func TestExecuteExistingRejectsNonPendingExecution(t *testing.T) {
	repo := &recoveryTestExecutionRepository{
		source: &migrationexecution.Execution{
			ID: 42, PlanID: 2, Status: migrationexecution.ExecutionRunning,
			ExecutionKind: migrationexecution.ExecutionKindInitial,
		},
	}
	svc := NewMigrationExecutionService(repoPlanForExistingTest(), repo, &recoveryTestDatabaseProvider{})

	_, err := svc.ExecuteExisting(context.Background(), 42)
	if err == nil || !strings.Contains(err.Error(), "is not PENDING") {
		t.Fatalf("expected PENDING-state validation error, got %v", err)
	}
}

func TestRecoverExistingRejectsInitialExecution(t *testing.T) {
	repo := &recoveryTestExecutionRepository{
		recovery: &migrationexecution.Execution{
			ID: 43, PlanID: 2, Status: migrationexecution.ExecutionPending,
			ExecutionKind: migrationexecution.ExecutionKindInitial,
		},
	}
	svc := NewMigrationExecutionService(repoPlanForExistingTest(), repo, &recoveryTestDatabaseProvider{})

	_, err := svc.RecoverExisting(context.Background(), 43)
	if err == nil || !strings.Contains(err.Error(), "not a valid RECOVERY execution") {
		t.Fatalf("expected RECOVERY-kind validation error, got %v", err)
	}
}

func repoPlanForExistingTest() *recoveryTestPlanRepository {
	return &recoveryTestPlanRepository{plan: newRecoveryTestPlan()}
}

func TestExecuteExistingCancelsPendingRecordWhenPlanValidationFails(t *testing.T) {
	repo := &isolationExecutionRepository{execution: migrationexecution.Execution{
		ID: 44, PlanID: 7, ExecutionKind: migrationexecution.ExecutionKindInitial,
		Status: migrationexecution.ExecutionPending,
	}}
	invalidPlan := &migrationplan.Plan{ID: 7}
	svc := NewMigrationExecutionService(
		&isolationPlanRepository{plan: invalidPlan}, repo,
		&isolationDatabaseProvider{},
	)

	_, err := svc.ExecuteExisting(context.Background(), 44)
	if err == nil {
		t.Fatal("expected plan validation error")
	}
	if repo.execution.Status != migrationexecution.ExecutionCancelled {
		t.Fatalf("execution status = %q, want CANCELLED", repo.execution.Status)
	}
}
