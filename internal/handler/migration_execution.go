package handler

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"

	"github.com/Anmol-20/gomigrate/internal/connection"
	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/service"
)

// MigrationExecutionServiceAPI is the service contract used by the HTTP
// handler. Keeping it as an interface makes the handler independently testable.
type MigrationExecutionServiceAPI interface {
	GetByID(ctx context.Context, id int64) (*migrationexecution.Execution, error)
	StaleExecutionReport(ctx context.Context, olderThanMinutes int) ([]migrationexecution.Execution, error)
	ReconcileExecution(ctx context.Context, executionID int64) (*service.ReconciliationReport, error)
	AssessRecovery(ctx context.Context, sourceExecutionID int64) (*service.RecoveryAssessment, error)
}

// QueuedMigrationExecutionServiceAPI is the asynchronous request contract.
// The HTTP handlers use this instead of the legacy synchronous service methods.
type QueuedMigrationExecutionServiceAPI interface {
	QueueExecution(ctx context.Context, planID int64) (*migrationexecution.Execution, error)
	QueueRecovery(ctx context.Context, sourceExecutionID int64) (*migrationexecution.Execution, error)
}

type MigrationExecutionHandler struct {
	service MigrationExecutionServiceAPI
}

func NewMigrationExecutionHandler(svc MigrationExecutionServiceAPI) *MigrationExecutionHandler {
	return &MigrationExecutionHandler{service: svc}
}

func (h *MigrationExecutionHandler) Execute(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "Invalid migration plan ID")
		return
	}
	queuedService, ok := h.service.(QueuedMigrationExecutionServiceAPI)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "Asynchronous migration queue is unavailable")
		return
	}
	execution, err := queuedService.QueueExecution(r.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, "Invalid migration plan ID")
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Migration plan not found")
			return
		}
		if errors.Is(err, migrationexecution.ErrPlanAlreadyClaimed) {
			writeError(
				w,
				http.StatusConflict,
				"Migration plan has already been executed or claimed",
			)
			return
		}
		if errors.Is(err, service.ErrQueueUnavailable) {
			writeError(w, http.StatusServiceUnavailable, "Asynchronous migration queue is unavailable")
			return
		}
		if errors.Is(err, connection.ErrNotFound) {
			writeError(w, http.StatusNotFound, "Target connection not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "Migration execution could not be started")
		return
	}
	writeAcceptedExecution(w, execution)
}

func (h *MigrationExecutionHandler) GetByID(
	w http.ResponseWriter,
	r *http.Request,
) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "Invalid migration execution ID")
		return
	}

	execution, err := h.service.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Migration execution not found")
			return
		}

		writeError(w, http.StatusInternalServerError, "Could not retrieve migration execution")
		return
	}

	writeJSON(w, http.StatusOK, execution)
}

// ListStale is a read-only diagnostic endpoint. Default threshold is 30 minutes.
func (h *MigrationExecutionHandler) ListStale(w http.ResponseWriter, r *http.Request) {
	threshold := 30
	if raw := r.URL.Query().Get("older_than_minutes"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > 10080 {
			writeError(w, http.StatusBadRequest, "older_than_minutes must be between 1 and 10080")
			return
		}
		threshold = parsed
	}
	executions, err := h.service.StaleExecutionReport(r.Context(), threshold)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not retrieve stale execution report")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"older_than_minutes": threshold,
		"count":              len(executions),
		"executions":         executions,
		"warning":            "Diagnostic only. RUNNING operation outcomes are not inferred and no SQL is rerun.",
	})
}

// Reconcile returns a read-only schema reconciliation report for an execution.
func (h *MigrationExecutionHandler) Reconcile(
	w http.ResponseWriter,
	r *http.Request,
) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "Invalid migration execution ID")
		return
	}

	report, err := h.service.ReconcileExecution(r.Context(), id)
	if err != nil {
		if errors.Is(err, service.ErrInvalidInput) {
			writeError(w, http.StatusBadRequest, "Invalid migration execution ID")
			return
		}

		if errors.Is(err, sql.ErrNoRows) {
			writeError(w, http.StatusNotFound, "Migration execution or associated plan not found")
			return
		}

		writeError(w, http.StatusInternalServerError, "Migration execution could not be reconciled")
		return
	}

	writeJSON(w, http.StatusOK, report)
}

// AssessRecovery returns a read-only assessment for a failed execution.
// An ineligible assessment is still a successful diagnostic response (200).
func (h *MigrationExecutionHandler) AssessRecovery(
	w http.ResponseWriter,
	r *http.Request,
) {
	id, err := parseExecutionID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid source execution ID")
		return
	}

	assessment, err := h.service.AssessRecovery(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, "Invalid source execution ID")
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "Recovery source execution or associated plan not found")
		case errors.Is(err, connection.ErrNotFound):
			writeError(w, http.StatusNotFound, "Target connection not found")
		case errors.Is(err, migrationexecution.ErrRecoveryNotAllowed):
			writeError(w, http.StatusConflict, "Execution is not an eligible recovery source")
		default:
			writeError(w, http.StatusInternalServerError, "Recovery assessment could not be completed")
		}
		return
	}

	writeJSON(w, http.StatusOK, assessment)
}

// Recover explicitly starts a new recovery execution linked to the failed
// source execution. The POST request itself is the caller's authorization.
func (h *MigrationExecutionHandler) Recover(
	w http.ResponseWriter,
	r *http.Request,
) {
	id, err := parseExecutionID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid source execution ID")
		return
	}

	queuedService, ok := h.service.(QueuedMigrationExecutionServiceAPI)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "Asynchronous migration queue is unavailable")
		return
	}
	execution, err := queuedService.QueueRecovery(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrInvalidInput):
			writeError(w, http.StatusBadRequest, "Invalid source execution ID")
		case errors.Is(err, sql.ErrNoRows):
			writeError(w, http.StatusNotFound, "Recovery source execution or associated plan not found")
		case errors.Is(err, connection.ErrNotFound):
			writeError(w, http.StatusNotFound, "Target connection not found")
		case errors.Is(err, migrationexecution.ErrRecoveryNotAllowed),
			errors.Is(err, migrationexecution.ErrRecoveryBlocked),
			errors.Is(err, migrationexecution.ErrExecutionAlreadyActive),
			errors.Is(err, migrationexecution.ErrPlanAlreadyClaimed):
			writeError(w, http.StatusConflict, "Recovery cannot be started for this execution")
		case errors.Is(err, service.ErrQueueUnavailable):
			writeError(w, http.StatusServiceUnavailable, "Asynchronous migration queue is unavailable")
		default:
			writeError(w, http.StatusInternalServerError, "Recovery execution could not be started")
		}
		return
	}

	writeAcceptedExecution(w, execution)
}

type acceptedExecutionResponse struct {
	ExecutionID           int64  `json:"execution_id"`
	PlanID                int64  `json:"plan_id"`
	Status                string `json:"status"`
	ExecutionKind         string `json:"execution_kind"`
	RecoveryOfExecutionID *int64 `json:"recovery_of_execution_id,omitempty"`
	StatusURL             string `json:"status_url"`
}

func writeAcceptedExecution(w http.ResponseWriter, execution *migrationexecution.Execution) {
	if execution == nil || execution.ID <= 0 || execution.Status != migrationexecution.ExecutionPending {
		writeError(w, http.StatusInternalServerError, "Migration execution was not persisted in PENDING state")
		return
	}

	statusURL := "/api/v1/migration-executions/" + strconv.FormatInt(execution.ID, 10)
	w.Header().Set("Location", statusURL)
	w.Header().Set("Retry-After", "2")
	writeJSON(w, http.StatusAccepted, acceptedExecutionResponse{
		ExecutionID:           execution.ID,
		PlanID:                execution.PlanID,
		Status:                execution.Status,
		ExecutionKind:         execution.ExecutionKind,
		RecoveryOfExecutionID: execution.RecoveryOfExecutionID,
		StatusURL:             statusURL,
	})
}

func parseExecutionID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid execution ID")
	}
	return id, nil
}
