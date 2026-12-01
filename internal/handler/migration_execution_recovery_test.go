package handler

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Anmol-20/gomigrate/internal/migrationexecution"
	"github.com/Anmol-20/gomigrate/internal/service"
)

type recoveryHandlerServiceStub struct {
	assessment         *service.RecoveryAssessment
	assessmentErr      error
	recovery           *migrationexecution.Execution
	recoveryErr        error
	assessmentCalls    int
	recoveryCalls      int
	queueRecoveryCalls int
	lastExecutionID    int64
}

func (s *recoveryHandlerServiceStub) Execute(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, nil
}

func (s *recoveryHandlerServiceStub) GetByID(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, nil
}

func (s *recoveryHandlerServiceStub) StaleExecutionReport(context.Context, int) ([]migrationexecution.Execution, error) {
	return nil, nil
}

func (s *recoveryHandlerServiceStub) ReconcileExecution(context.Context, int64) (*service.ReconciliationReport, error) {
	return nil, nil
}

func (s *recoveryHandlerServiceStub) AssessRecovery(_ context.Context, id int64) (*service.RecoveryAssessment, error) {
	s.assessmentCalls++
	s.lastExecutionID = id
	return s.assessment, s.assessmentErr
}

func (s *recoveryHandlerServiceStub) Recover(_ context.Context, id int64) (*migrationexecution.Execution, error) {
	s.recoveryCalls++
	s.lastExecutionID = id
	return s.recovery, s.recoveryErr
}

func (s *recoveryHandlerServiceStub) QueueExecution(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, nil
}

func (s *recoveryHandlerServiceStub) QueueRecovery(_ context.Context, id int64) (*migrationexecution.Execution, error) {
	s.queueRecoveryCalls++
	s.lastExecutionID = id
	return s.recovery, s.recoveryErr
}

func newRecoveryHandlerRequest(method, path, id string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(""))
	req.SetPathValue("id", id)
	return req
}

func TestAssessRecoveryHandlerReturnsAssessment(t *testing.T) {
	stub := &recoveryHandlerServiceStub{
		assessment: &service.RecoveryAssessment{
			SourceExecutionID: 7,
			PlanID:            3,
			Eligible:          false,
			Reason:            "A schema mismatch blocks recovery.",
		},
	}
	handler := NewMigrationExecutionHandler(stub)
	recorder := httptest.NewRecorder()

	handler.AssessRecovery(recorder, newRecoveryHandlerRequest(http.MethodGet, "/", "7"))

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status %d, got %d: %s", http.StatusOK, recorder.Code, recorder.Body.String())
	}
	if stub.assessmentCalls != 1 || stub.lastExecutionID != 7 {
		t.Fatalf("unexpected service call: calls=%d executionID=%d", stub.assessmentCalls, stub.lastExecutionID)
	}
	if !strings.Contains(recorder.Body.String(), `"eligible":false`) {
		t.Fatalf("expected ineligible assessment in response, got %s", recorder.Body.String())
	}
}

func TestAssessRecoveryHandlerRejectsInvalidID(t *testing.T) {
	stub := &recoveryHandlerServiceStub{}
	handler := NewMigrationExecutionHandler(stub)
	recorder := httptest.NewRecorder()

	handler.AssessRecovery(recorder, newRecoveryHandlerRequest(http.MethodGet, "/", "0"))

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, recorder.Code)
	}
	if stub.assessmentCalls != 0 {
		t.Fatal("service should not be called for an invalid ID")
	}
}

func TestAssessRecoveryHandlerMapsErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "not found", err: sql.ErrNoRows, want: http.StatusNotFound},
		{name: "recovery not allowed", err: migrationexecution.ErrRecoveryNotAllowed, want: http.StatusConflict},
		{name: "unexpected error", err: errors.New("database unavailable"), want: http.StatusInternalServerError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &recoveryHandlerServiceStub{assessmentErr: tt.err}
			handler := NewMigrationExecutionHandler(stub)
			recorder := httptest.NewRecorder()
			handler.AssessRecovery(recorder, newRecoveryHandlerRequest(http.MethodGet, "/", "7"))
			if recorder.Code != tt.want {
				t.Fatalf("expected status %d, got %d: %s", tt.want, recorder.Code, recorder.Body.String())
			}
		})
	}
}

func TestRecoverHandlerReturnsAcceptedExecution(t *testing.T) {
	parentID := int64(7)
	stub := &recoveryHandlerServiceStub{
		recovery: &migrationexecution.Execution{
			ID:                    12,
			PlanID:                3,
			Status:                migrationexecution.ExecutionPending,
			ExecutionKind:         migrationexecution.ExecutionKindRecovery,
			RecoveryOfExecutionID: &parentID,
		},
	}
	handler := NewMigrationExecutionHandler(stub)
	recorder := httptest.NewRecorder()

	handler.Recover(recorder, newRecoveryHandlerRequest(http.MethodPost, "/", "7"))

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("expected status %d, got %d: %s", http.StatusAccepted, recorder.Code, recorder.Body.String())
	}
	if stub.queueRecoveryCalls != 1 || stub.lastExecutionID != 7 {
		t.Fatalf("unexpected service call: calls=%d executionID=%d", stub.queueRecoveryCalls, stub.lastExecutionID)
	}
	if !strings.Contains(recorder.Body.String(), `"recovery_of_execution_id":7`) {
		t.Fatalf("expected recovery lineage in response, got %s", recorder.Body.String())
	}
	if got := recorder.Header().Get("Location"); got != "/api/v1/migration-executions/12" {
		t.Fatalf("Location = %q", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q", got)
	}
}

func TestRecoverHandlerRejectsInvalidID(t *testing.T) {
	stub := &recoveryHandlerServiceStub{}
	handler := NewMigrationExecutionHandler(stub)
	recorder := httptest.NewRecorder()

	handler.Recover(recorder, newRecoveryHandlerRequest(http.MethodPost, "/", "abc"))

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, recorder.Code)
	}
	if stub.queueRecoveryCalls != 0 {
		t.Fatal("service should not be called for an invalid ID")
	}
}

func TestRecoverHandlerMapsConflictErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "recovery blocked", err: migrationexecution.ErrRecoveryBlocked},
		{name: "recovery not allowed", err: migrationexecution.ErrRecoveryNotAllowed},
		{name: "active execution", err: migrationexecution.ErrExecutionAlreadyActive},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &recoveryHandlerServiceStub{recoveryErr: tt.err}
			handler := NewMigrationExecutionHandler(stub)
			recorder := httptest.NewRecorder()
			handler.Recover(recorder, newRecoveryHandlerRequest(http.MethodPost, "/", "7"))
			if recorder.Code != http.StatusConflict {
				t.Fatalf("expected status %d, got %d: %s", http.StatusConflict, recorder.Code, recorder.Body.String())
			}
		})
	}
}
