// Package migrationexecution contains the persistent execution domain model.
// SQL execution is intentionally implemented in a later layer.
package migrationexecution

import (
	"errors"
	"fmt"
	"time"
)

var (
	ErrInvalidTransition          = errors.New("invalid migration execution status transition")
	ErrInvalidOperationTransition = errors.New("invalid migration operation status transition")
	ErrPlanAlreadyClaimed         = errors.New("migration plan has already been executed or claimed")
	ErrInvalidExecutionKind       = errors.New("invalid migration execution kind")
	ErrRecoveryNotAllowed         = errors.New("migration recovery is not allowed")
	ErrRecoveryBlocked            = errors.New("migration recovery is blocked by schema reconciliation")
	ErrExecutionAlreadyActive     = errors.New("an execution is already active for this migration plan")
)

const (
	ExecutionPending   = "PENDING"
	ExecutionRunning   = "RUNNING"
	ExecutionCompleted = "COMPLETED"
	ExecutionFailed    = "FAILED"
	ExecutionCancelled = "CANCELLED"

	OperationPending      = "PENDING"
	OperationRunning      = "RUNNING"
	OperationCompleted    = "COMPLETED"
	OperationFailed       = "FAILED"
	OperationSkipped      = "SKIPPED"
	ExecutionKindInitial  = "INITIAL"
	ExecutionKindRecovery = "RECOVERY"
)

type Execution struct {
	ID                    int64       `json:"id"`
	PlanID                int64       `json:"plan_id"`
	Status                string      `json:"status"`
	StartedAt             *time.Time  `json:"started_at,omitempty"`
	CompletedAt           *time.Time  `json:"completed_at,omitempty"`
	ErrorMessage          string      `json:"error_message,omitempty"`
	CreatedAt             time.Time   `json:"created_at"`
	UpdatedAt             time.Time   `json:"updated_at"`
	Operations            []Operation `json:"operations"`
	ExecutionKind         string      `json:"execution_kind"`
	RecoveryOfExecutionID *int64      `json:"recovery_of_execution_id,omitempty"`
}

type Operation struct {
	ID           int64      `json:"id"`
	ExecutionID  int64      `json:"execution_id"`
	OperationID  int        `json:"operation_id"`
	Type         string     `json:"type"`
	Table        string     `json:"table"`
	Status       string     `json:"status"`
	StartedAt    *time.Time `json:"started_at,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	ErrorMessage string     `json:"error_message,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

func ValidExecutionTransition(from, to string) error {
	allowed := map[string]map[string]bool{
		ExecutionPending: {ExecutionRunning: true, ExecutionCancelled: true},
		ExecutionRunning: {ExecutionCompleted: true, ExecutionFailed: true, ExecutionCancelled: true},
	}
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidTransition, from, to)
	}
	return nil
}

func ValidOperationTransition(from, to string) error {
	allowed := map[string]map[string]bool{
		OperationPending: {OperationRunning: true, OperationSkipped: true},
		OperationRunning: {OperationCompleted: true, OperationFailed: true},
	}
	if !allowed[from][to] {
		return fmt.Errorf("%w: %s -> %s", ErrInvalidOperationTransition, from, to)
	}
	return nil
}

// ValidateExecutionKind ensures that the execution kind and its recovery
// relationship are consistent.
func ValidateExecutionKind(kind string, recoveryOfExecutionID *int64) error {
	switch kind {
	case ExecutionKindInitial:
		if recoveryOfExecutionID != nil {
			return fmt.Errorf(
				"%w: initial execution cannot reference another execution",
				ErrInvalidExecutionKind,
			)
		}

	case ExecutionKindRecovery:
		if recoveryOfExecutionID == nil || *recoveryOfExecutionID <= 0 {
			return fmt.Errorf(
				"%w: recovery execution must reference a valid previous execution",
				ErrInvalidExecutionKind,
			)
		}

	default:
		return fmt.Errorf(
			"%w: unsupported execution kind %q",
			ErrInvalidExecutionKind,
			kind,
		)
	}

	return nil
}

// ValidateRecoverySource checks whether an existing execution can be used
// as the source of a new recovery attempt.
func ValidateRecoverySource(source *Execution, planID int64) error {
	if source == nil {
		return fmt.Errorf("%w: source execution is nil", ErrRecoveryNotAllowed)
	}

	if source.ID <= 0 || planID <= 0 {
		return fmt.Errorf("%w: invalid execution or plan ID", ErrRecoveryNotAllowed)
	}

	if source.PlanID != planID {
		return fmt.Errorf(
			"%w: source execution belongs to plan %d, not plan %d",
			ErrRecoveryNotAllowed,
			source.PlanID,
			planID,
		)
	}

	if source.Status != ExecutionFailed {
		return fmt.Errorf(
			"%w: source execution status is %s; only FAILED executions can be recovered",
			ErrRecoveryNotAllowed,
			source.Status,
		)
	}

	if err := ValidateExecutionKind(
		source.ExecutionKind,
		source.RecoveryOfExecutionID,
	); err != nil {
		return fmt.Errorf("%w: invalid source execution metadata: %v",
			ErrRecoveryNotAllowed, err)
	}

	if source.RecoveryOfExecutionID != nil &&
		*source.RecoveryOfExecutionID == source.ID {
		return fmt.Errorf(
			"%w: execution cannot reference itself",
			ErrRecoveryNotAllowed,
		)
	}

	return nil
}
