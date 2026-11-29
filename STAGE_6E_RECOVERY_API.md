# Stage 6E — Recovery HTTP API

## Endpoints

### 1. Read-only recovery assessment

```http
GET /api/v1/migration-executions/{id}/recovery-assessment
```

Returns the schema-based recovery assessment for a failed source execution.
This endpoint is read-only: it does not create a recovery execution and does
not execute migration SQL.

An assessment with `eligible: false` is still returned with HTTP `200 OK`;
inspect `reason`, `blocking_operations`, and the operation findings to
understand why recovery is unavailable.

Example PowerShell request:

```powershell
Invoke-RestMethod `
  -Uri "http://localhost:8080/api/v1/migration-executions/4/recovery-assessment" `
  -Method GET
```

### 2. Explicitly start recovery

```http
POST /api/v1/migration-executions/{id}/recover
```

The POST request is the explicit authorization to start recovery. No request
body is required. The service rechecks the source execution and performs a
complete schema reconciliation while holding the validation database advisory
lock before creating a separate recovery execution.

Example PowerShell request:

```powershell
Invoke-RestMethod `
  -Uri "http://localhost:8080/api/v1/migration-executions/4/recover" `
  -Method POST
```

The response contains the new recovery execution, including its
`execution_kind: RECOVERY` and `recovery_of_execution_id` lineage fields.
Use the returned execution ID with the existing status endpoint:

```powershell
Invoke-RestMethod `
  -Uri "http://localhost:8080/api/v1/migration-executions/5" `
  -Method GET
```

Replace the example IDs with the actual source and recovery execution IDs.

## HTTP status behavior

| Status | Meaning |
|---|---|
| `200 OK` | Assessment completed, whether eligible or not |
| `202 Accepted` | Recovery request completed its service call and returned the recovery execution record |
| `400 Bad Request` | Invalid or non-positive execution ID |
| `404 Not Found` | Source execution, associated plan, or target connection not found |
| `409 Conflict` | Source is not recoverable, schema findings block recovery, or another execution is active for the plan |
| `500 Internal Server Error` | Unexpected persistence or service failure |

## Safety behavior

- Assessment never executes SQL or creates an execution record.
- Recovery only accepts a valid `FAILED` source execution.
- `PRESENT` operations are recorded as `SKIPPED` in the new recovery execution.
- Only `MISSING` operations are eligible to execute.
- `MISMATCH`, `AMBIGUOUS`, and unsupported findings block the entire recovery before a recovery record is created.
- Recovery is linked to its source execution and does not modify the initial plan claim.
- Execution remains restricted to `gomigrate_execution_test` and the pinned, advisory-locked connection.

## Local verification

Run from the project root in PowerShell:

```powershell
gofmt -w .\cmd\api\main.go .\internal\handler\migration_execution.go .\internal\handler\migration_execution_recovery_test.go

go test ./internal/handler -v
go test ./...
go test -race ./...
go vet ./...
go build ./...
```

The MySQL integration test remains opt-in. Do not use `target_db` or
`gomigrate_validation` for execution or recovery testing.
