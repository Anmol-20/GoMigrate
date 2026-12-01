# Stage 6F — Recovery Reliability

## Batch 6F.1: Service failure-path coverage

This batch adds focused tests for recovery safety and failure handling.

### Added tests

- `TestRecoverMarksFailedOperationAndSkipsRemainingOperations`
  - Simulates a MySQL DDL failure during recovery.
  - Verifies the failed operation is recorded as `FAILED`.
  - Verifies later operations remain unexecuted and are recorded as `SKIPPED`.
  - Verifies the recovery execution is marked `FAILED`.

- `TestRecoverDoesNotCreateRecordWhenValidationLockIsBusy`
  - Simulates `GET_LOCK()` returning `0`.
  - Verifies recovery stops before schema discovery and before creating a recovery record.

- `TestRecoverRefusesUnexpectedDatabaseBeforeCreatingRecord`
  - Simulates the pinned connection selecting `target_db` instead of `gomigrate_execution_test`.
  - Verifies recovery is refused before schema discovery and before creating a recovery record.

### Existing recovery coverage retained

- Reconciliation blocks `MISMATCH` findings before creating a recovery record.
- Existing objects are skipped and missing objects are executed.
- Recovery execution records preserve parent execution lineage.
- Repository tests cover non-failed sources and duplicate active-execution conflicts.

### Verification

Run from the project root:

```powershell
gofmt -w .\internal\service\migration_execution_recovery_test.go
go test ./internal/service -run '^TestRecover' -v
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

### Safety notes

- These tests use `go-sqlmock`; they do not connect to MySQL or execute real DDL.
- No database migration is introduced in this batch.
- Live integration coverage is reserved for a separately gated test batch. It must use only `gomigrate_execution_test` and must never target `target_db` or `gomigrate_validation`.


## Batch 6F.3: Final recovery reliability review

### Production behavior hardened

- If a recovery execution record is created but the `PENDING -> RUNNING`
  transition fails, the service makes a best-effort `PENDING -> CANCELLED`
  transition. This releases the generated active-plan slot when metadata
  persistence is available, rather than leaving an avoidable PENDING record.

### Added service tests

- `TestRecoverCancelsPendingRecordWhenStartTransitionFails`
  - Injects a one-time metadata failure when starting the recovery.
  - Verifies the persisted recovery record is best-effort cancelled.
- `TestRecoverHandlesCompletionMetadataFailureAfterDDL`
  - Simulates successful DDL followed by a transient failure to persist the
    operation's COMPLETED status.
  - Verifies the service records the operation and recovery as FAILED when
    the follow-up metadata writes succeed. The real schema must still be
    reconciled before any subsequent attempt.
- `TestRecoverDoesNotCreateRecordWhenSchemaDiscoveryConnectionFails`
  - Simulates a connection reset during live schema discovery.
  - Verifies recovery is not created when preflight cannot complete.
- `TestConcurrentRecoveriesOnlyOnePassesValidationLock`
  - Starts two recovery service calls concurrently.
  - Simulates one request acquiring the validation lock and the other being
    rejected as busy.
  - Verifies only the lock holder creates a recovery execution.

### Live MySQL lock-contention coverage

The opt-in `TestMySQLRecoveryIntegration` now acquires the validation advisory
lock from a separate MySQL session before invoking recovery. It verifies that
a competing recovery request is rejected and creates no recovery record.
After releasing the lock, the test performs the normal partial-recovery flow.

### Verification

Run:

```powershell
gofmt -w .\internal\service\migration_execution.go
gofmt -w .\internal\service\migration_execution_recovery_test.go
gofmt -w .\internal\service\migration_execution_recovery_integration_test.go

go test ./internal/service -run '^(TestRecover|TestConcurrentRecoveries)' -v
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Then run the live MySQL integration test separately:

```powershell
$env:GOMIGRATE_INTEGRATION = "1"
go test ./internal/service -run '^TestMySQLRecoveryIntegration$' -v
Remove-Item Env:GOMIGRATE_INTEGRATION
```

No SQL migration is introduced in this batch. The live test must continue to use
only `gomigrate_execution_test`; `target_db` and `gomigrate_validation` remain
off-limits.
