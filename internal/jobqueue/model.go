// Package jobqueue provides durable, database-backed execution job primitives.
package jobqueue

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	ErrInvalidJob           = errors.New("invalid migration job")
	ErrLeaseLost            = errors.New("migration job lease is no longer owned by this worker")
	ErrWorkerAlreadyRunning = errors.New("another GoMigrate background worker already holds the singleton lock")
)

const (
	TypeExecute = "EXECUTE"
	TypeRecover = "RECOVER"

	StatusPending                = "PENDING"
	StatusProcessing             = "PROCESSING"
	StatusCompleted              = "COMPLETED"
	StatusFailed                 = "FAILED"
	StatusReconciliationRequired = "RECONCILIATION_REQUIRED"
)

type Job struct {
	ID          int64      `json:"id"`
	ExecutionID int64      `json:"execution_id"`
	Type        string     `json:"type"`
	Status      string     `json:"status"`
	Attempts    int        `json:"attempts"`
	AvailableAt time.Time  `json:"available_at"`
	LockedBy    string     `json:"locked_by,omitempty"`
	LockedUntil *time.Time `json:"locked_until,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

func ValidateJobType(jobType string) error {
	switch strings.TrimSpace(jobType) {
	case TypeExecute, TypeRecover:
		return nil
	default:
		return fmt.Errorf("%w: unsupported job type %q", ErrInvalidJob, jobType)
	}
}

func ValidateWorkerLease(workerID string, lease time.Duration) error {
	if strings.TrimSpace(workerID) == "" || len(workerID) > 128 {
		return fmt.Errorf("%w: worker ID must contain 1 to 128 characters", ErrInvalidJob)
	}
	if lease < time.Second || lease > 10*time.Minute {
		return fmt.Errorf("%w: lease must be between 1 second and 10 minutes", ErrInvalidJob)
	}
	return nil
}
