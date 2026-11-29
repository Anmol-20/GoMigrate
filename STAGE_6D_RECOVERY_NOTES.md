# Stage 6D — Recovery execution

## Included in this batch

- Schema discovery now accepts either `*sql.DB` or `*sql.Conn` through `mysqlclient.SchemaQueryer`.
- Reconciliation report construction is shared between read-only assessment and the recovery executor.
- `MigrationExecutionService.Recover` performs a full schema preflight while holding the validation database advisory lock on a pinned connection.
- Recovery is blocked before creating a recovery record if any operation is `MISMATCH`, `AMBIGUOUS`, or unsupported, or if no operation is missing.
- A recovery execution is persisted separately and linked to its failed source execution. It does not create or alter the initial plan execution claim.
- Operations already present in the schema are marked `SKIPPED`; only missing operations are executed.
- On an execution failure, the failed operation is marked `FAILED`, remaining pending operations are skipped, and the recovery execution is marked `FAILED` on a best-effort basis.

## Database changes

No new SQL migration is introduced in this batch. It uses the execution recovery metadata from migration `006_add_execution_recovery_metadata.sql` and the existing active-execution uniqueness constraint.

## API status

The recovery service method is implemented. HTTP assessment and recovery routes were added in Stage 6E; see `STAGE_6E_RECOVERY_API.md`.

## Local verification

Run from the project root in PowerShell:

```powershell
gofmt -w .\internal\mysqlclient\schema.go .\internal\mysqlclient\schema_test.go .\internal\service\migration_execution.go .\internal\service\migration_execution_isolation_test.go .\internal\service\recovery_assessment_service_test.go .\internal\service\migration_execution_recovery_test.go .\internal\migrationexecution\model.go .\internal\repository\migration_execution.go

go test ./internal/mysqlclient -v
go test ./internal/repository -v
go test ./internal/service -v
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

Live integration tests remain opt-in with `GOMIGRATE_INTEGRATION=1`. Keep the validation database configured as `gomigrate_execution_test`; do not use `target_db` or `gomigrate_validation` for execution tests.
