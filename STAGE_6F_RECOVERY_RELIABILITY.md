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
