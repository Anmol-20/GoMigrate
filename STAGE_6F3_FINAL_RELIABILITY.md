# Stage 6F.3 — Final Recovery Reliability Review

## Scope

This batch closes the remaining recovery reliability gaps identified after the
Stage 6F.2 live partial-recovery test.

## Production change

`MigrationExecutionService.Recover` now makes a best-effort transition from
`PENDING` to `CANCELLED` when a newly persisted recovery execution cannot be
started (`PENDING -> RUNNING` fails). This avoids leaving an active-plan slot
occupied by a record that never began executing, provided the metadata store
accepts the cancellation update.

The operation is best-effort: if the metadata database remains unavailable,
the record may still require operator inspection. The service does not claim
that it can repair an unavailable metadata store.

## Unit tests

- Concurrent recovery calls: exactly one simulated lock holder proceeds; the
  competing call receives the busy response and creates no recovery record.
- Schema discovery connection failure: recovery is not created.
- Start-transition metadata failure: pending recovery is cancelled when the
  follow-up metadata update succeeds.
- DDL succeeds but operation-completion metadata write fails: the service
  best-effort records the operation and execution as FAILED. Because DDL may
  already have committed, the schema must be reconciled before any retry.

## Live integration test

The existing opt-in `TestMySQLRecoveryIntegration` now tests real MySQL
advisory-lock contention using a second pinned session. It verifies that a
competing request does not create a recovery record, then releases the lock
and continues the real partial-recovery test.

## Commands

```powershell
go test ./internal/service -run '^(TestRecover|TestConcurrentRecoveries)' -v
go test ./...

go test -race ./...
go vet ./...
go build ./...

$env:GOMIGRATE_INTEGRATION = "1"
go test ./internal/service -run '^TestMySQLRecoveryIntegration$' -v
Remove-Item Env:GOMIGRATE_INTEGRATION
```

## Database boundaries

- Metadata database: `gomigrate`
- Execution integration database: `gomigrate_execution_test`
- Never execute test DDL against `target_db` or `gomigrate_validation`.
- No new SQL migration is required.
