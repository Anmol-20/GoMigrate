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

type asyncExecutionHandlerStub struct {
	execution *migrationexecution.Execution
	err       error
	calls     int
	planID    int64
}

func (s *asyncExecutionHandlerStub) Execute(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, errors.New("legacy synchronous Execute must not be called")
}
func (s *asyncExecutionHandlerStub) GetByID(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, nil
}
func (s *asyncExecutionHandlerStub) StaleExecutionReport(context.Context, int) ([]migrationexecution.Execution, error) {
	return nil, nil
}
func (s *asyncExecutionHandlerStub) ReconcileExecution(context.Context, int64) (*service.ReconciliationReport, error) {
	return nil, nil
}
func (s *asyncExecutionHandlerStub) AssessRecovery(context.Context, int64) (*service.RecoveryAssessment, error) {
	return nil, nil
}
func (s *asyncExecutionHandlerStub) Recover(context.Context, int64) (*migrationexecution.Execution, error) {
	return nil, errors.New("legacy synchronous Recover must not be called")
}
func (s *asyncExecutionHandlerStub) QueueExecution(_ context.Context, planID int64) (*migrationexecution.Execution, error) {
	s.calls++
	s.planID = planID
	return s.execution, s.err
}
func (s *asyncExecutionHandlerStub) QueueRecovery(_ context.Context, sourceID int64) (*migrationexecution.Execution, error) {
	s.calls++
	s.planID = sourceID
	return s.execution, s.err
}

func TestExecuteHandlerQueuesAndReturnsAccepted(t *testing.T) {
	stub := &asyncExecutionHandlerStub{
		execution: &migrationexecution.Execution{
			ID: 42, PlanID: 9,
			ExecutionKind: migrationexecution.ExecutionKindInitial,
			Status:        migrationexecution.ExecutionPending,
		},
	}
	handler := NewMigrationExecutionHandler(stub)
	request := httptest.NewRequest(http.MethodPost, "/api/v1/migration-plans/9/execute", nil)
	request.SetPathValue("id", "9")
	recorder := httptest.NewRecorder()

	handler.Execute(recorder, request)

	if recorder.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want %d: %s", recorder.Code, http.StatusAccepted, recorder.Body.String())
	}
	if stub.calls != 1 || stub.planID != 9 {
		t.Fatalf("queue calls=%d planID=%d", stub.calls, stub.planID)
	}
	if got := recorder.Header().Get("Location"); got != "/api/v1/migration-executions/42" {
		t.Fatalf("Location = %q", got)
	}
	if got := recorder.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q", got)
	}
	if !strings.Contains(recorder.Body.String(), `"status":"PENDING"`) {
		t.Fatalf("response should show PENDING execution: %s", recorder.Body.String())
	}
}

func TestExecuteHandlerMapsAlreadyClaimedPlan(t *testing.T) {
	stub := &asyncExecutionHandlerStub{err: migrationexecution.ErrPlanAlreadyClaimed}
	handler := NewMigrationExecutionHandler(stub)
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.SetPathValue("id", "9")
	recorder := httptest.NewRecorder()

	handler.Execute(recorder, request)

	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusConflict)
	}
}

func TestExecuteHandlerRejectsInvalidPlanID(t *testing.T) {
	stub := &asyncExecutionHandlerStub{}
	handler := NewMigrationExecutionHandler(stub)
	request := httptest.NewRequest(http.MethodPost, "/", nil)
	request.SetPathValue("id", "0")
	recorder := httptest.NewRecorder()

	handler.Execute(recorder, request)

	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusBadRequest)
	}
	if stub.calls != 0 {
		t.Fatal("queue service must not be called for invalid plan ID")
	}
}

func TestExecuteHandlerMapsMissingPlanAndUnavailableQueue(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "missing plan", err: sql.ErrNoRows, want: http.StatusNotFound},
		{name: "queue unavailable", err: service.ErrQueueUnavailable, want: http.StatusServiceUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &asyncExecutionHandlerStub{err: tt.err}
			handler := NewMigrationExecutionHandler(stub)
			request := httptest.NewRequest(http.MethodPost, "/", nil)
			request.SetPathValue("id", "9")
			recorder := httptest.NewRecorder()

			handler.Execute(recorder, request)

			if recorder.Code != tt.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, tt.want, recorder.Body.String())
			}
		})
	}
}
