# Stage 6F.2 — Live MySQL Recovery Integration Test

This opt-in integration test exercises the production recovery service against a real MySQL instance.

## Safety requirements

- The metadata connection must select `gomigrate`; the test refuses to run if `DB_NAME` differs.
- The saved target connection is opened through `ConnectionService.OpenValidationDatabase`, which overrides the selected schema with `gomigrate_execution_test`.
- The test verifies `SELECT DATABASE()` before creating any fixture table.
- It creates two uniquely named tables prefixed with `gm_recovery_`.
- It creates a temporary persisted plan and a simulated partially failed initial execution.
- It assesses recovery, runs recovery, and verifies the original execution history and recovery lineage.
- Cleanup drops only the two generated fixture tables and removes only the plan/execution rows created by this test.
- `target_db` and `gomigrate_validation` are not selected or modified.

## Run from PowerShell

Ensure the project root `.env` contains the normal metadata database configuration and that saved connection IDs 1 (source) and 3 (target) exist. The target credentials must have DDL privileges on `gomigrate_execution_test`.

```powershell
$env:GOMIGRATE_INTEGRATION = "1"
go test ./internal/service -run '^TestMySQLRecoveryIntegration$' -v
Remove-Item Env:GOMIGRATE_INTEGRATION
```

If your saved connection IDs differ, set these before running the test:

```powershell
$env:GOMIGRATE_TEST_SOURCE_CONNECTION_ID = "1"
$env:GOMIGRATE_TEST_TARGET_CONNECTION_ID = "3"
```

The defaults are 1 and 3. The integration test is skipped during ordinary `go test ./...` runs unless `GOMIGRATE_INTEGRATION=1` is set.

## Expected behavior

1. Initial execution operation 1 creates the parent fixture table and is recorded as `COMPLETED`.
2. Initial execution operation 2 is recorded as `FAILED` before its DDL is applied, simulating an interruption after partial execution.
3. Live recovery assessment reports operation 1 as `PRESENT` and operation 2 as `MISSING`.
4. Recovery records operation 1 as `SKIPPED` and executes operation 2 to `COMPLETED`.
5. The recovery execution is `COMPLETED`, has kind `RECOVERY`, and references the original failed execution.
6. The original execution remains `FAILED` with its original operation history unchanged.
7. A fresh schema discovery confirms both expected table definitions are `PRESENT`.


## Additional lock-contention assertion (Stage 6F.3)

Before the successful recovery, the integration test now acquires
`gomigrate:execution:gomigrate_execution_test` on a separate pinned MySQL
session. A competing call to `Recover` must return the validation-database-busy
error, and a metadata query verifies that no RECOVERY execution row was
created. The test then releases the lock and continues with the original
successful recovery scenario.
