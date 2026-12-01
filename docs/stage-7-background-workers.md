# Stage 7 — Background workers and asynchronous execution

## Stage 7.1: durable queue foundation

GoMigrate has the schema and domain/repository primitives for a MySQL-backed
execution queue:

- `migration_jobs` stores one durable job per migration execution.
- `EXECUTE` and `RECOVER` distinguish initial execution from recovery work.
- `ClaimNext` uses a transaction and `SELECT ... FOR UPDATE SKIP LOCKED` so
  multiple workers can claim different jobs without double-claiming one row.
- Claims have a worker ID and expiring lease. Long-running workers must call
  `ExtendLease` periodically.
- Completion and failure are conditional on the worker still owning the lease.
- An expired `PROCESSING` job becomes `RECONCILIATION_REQUIRED`. It is never
  silently returned to `PENDING`, because MySQL DDL may have committed before a
  worker crashed. Replaying it blindly could duplicate or damage schema changes.

## Stage 7.2: atomic queued execution creation

The execution repository now exposes separate queued creation methods:

- `CreateQueued` persists the initial plan claim, execution row, operation rows,
  and `EXECUTE` job in one metadata transaction.
- `CreateRecoveryQueued` validates and locks the failed source execution, then
  persists the recovery row, operation rows, and `RECOVER` job in one
  transaction.
- If the job insert fails, the transaction rolls back. The execution cannot be
  committed without its corresponding job.
- Existing `Create` and `CreateRecovery` remain synchronous-compatible and do
  not enqueue jobs. This is deliberate: until a worker is wired in, enqueueing
  from the existing synchronous service would leave unconsumed jobs and create
  two competing execution paths.

The HTTP execution and recovery routes remain synchronous. The queued methods
are repository primitives and are not yet called by the API.

## Stage 7.3: process existing execution records

The service now separates persistence from processing:

- `Execute` retains the current synchronous API behavior: it validates the plan,
  creates an INITIAL execution, then delegates to `ExecuteExisting`.
- `ExecuteExisting` accepts an existing PENDING INITIAL execution ID, loads its
  persisted plan, transitions that record to RUNNING, and performs the existing
  pinned-connection/advisory-lock execution flow. It never creates another
  execution or job.
- `Recover` retains the current synchronous recovery flow.
- `RecoverExisting` accepts an existing PENDING RECOVERY execution ID, loads
  its linked FAILED source, obtains the validation advisory lock, reconciles
  the complete schema, and then processes the existing recovery operation rows.
  It never creates another recovery execution.
- If queued work cannot pass preflight before entering RUNNING, its PENDING
  execution is best-effort transitioned to CANCELLED so it is not left looking
  queued after its job has stopped.
- Recovery still skips PRESENT operations, executes only MISSING operations,
  and blocks MISMATCH/AMBIGUOUS findings. No automatic DDL replay is introduced.

The HTTP routes are still synchronous in this stage. The new existing-record
methods are the processing entry points the worker will call in Stage 7.4.

## Planned sequence

1. **7.1 — Queue foundation:** schema, job model, transactional enqueue helper,
   lease-based claim, heartbeat, completion/failure, and tests.
2. **7.2 — Atomic persistence:** add explicit queued initial/recovery creation
   paths, with transaction rollback tests.
3. **7.3 — Execution refactor:** complete; separate execution-record creation
   from processing and process existing execution IDs without duplicates.
4. **7.4 — Worker runtime:** configurable worker identity, polling, lease
   heartbeat, graceful shutdown, bounded concurrency, and stale-job handling.
5. **7.5 — Asynchronous API:** return `202 Accepted` after durable enqueue;
   retain execution status/reconciliation endpoints.
6. **7.6 — Events and integrations:** add Kafka only for downstream events and
   notifications after the database queue is reliable. Redis remains optional
   for caching, not the source of truth for migration jobs.

## Safety invariants

- The metadata database is the source of truth for jobs and execution history.
- A job must reference an existing execution; one execution can have only one
  queue job.
- Queue delivery is not treated as permission to replay DDL.
- Lease expiry requires reconciliation, not automatic retry.
- The existing dedicated validation database isolation and MySQL advisory lock
  remain mandatory in the worker implementation.


## Stage 7.4: worker runtime

A separate `cmd/worker` process consumes the durable queue. The HTTP API does
not start a worker goroutine; API and worker processes can be deployed and
scaled independently.

- `cmd/worker` runs as a separate process from the HTTP API.
- The worker acquires a MySQL singleton advisory lock before polling. Only one
  worker process may consume the queue in this release.
- `internal/worker` processes one job at a time. This is intentional: the
  current execution engine uses one shared validation database protected by a
  single advisory lock. Higher concurrency or multiple worker replicas would
  cause lock contention and could incorrectly fail jobs.
- `EXECUTE` dispatches to `ExecuteExisting`; `RECOVER` dispatches to
  `RecoverExisting`.
- Each active job has a heartbeat that extends its lease. A heartbeat failure
  cancels processing and the worker does not attempt to complete or fail a job
  using an uncertain lease. The expired job is later moved to
  `RECONCILIATION_REQUIRED` by the queue claimant.
- Completion, failure, and explicit reconciliation transitions require the
  worker to own a non-expired lease.
- The queue pauses new claims while any job is PROCESSING or
  RECONCILIATION_REQUIRED. An uncertain job therefore blocks later DDL until
  the operator has reconciled it.
- On shutdown, the worker stops claiming new jobs and gives active jobs time to
  finish. If the grace period expires, it cancels active job contexts; uncertain
  outcomes require reconciliation. If the shutdown deadline expires twice, the
  process returns an error without releasing the singleton lock while a job
  goroutine may still be active; terminating the process releases the MySQL
  session lock.
- Jobs are not automatically retried. A failed job and an execution with
  `FAILED`/`CANCELLED` status remain visible for operator assessment.

Run locally from the project root:

```powershell
go run ./cmd/worker
```

Optional worker environment variables:

| Variable | Default | Meaning |
|---|---:|---|
| `GOMIGRATE_WORKER_ID` | hostname + process ID | Unique process identity; max 128 characters |
| `GOMIGRATE_WORKER_POLL_INTERVAL` | `1s` | Queue poll interval |
| `GOMIGRATE_WORKER_LEASE_DURATION` | `60s` | Job lease duration |
| `GOMIGRATE_WORKER_HEARTBEAT_INTERVAL` | `15s` | Lease renewal interval; must be less than half the lease |
| `GOMIGRATE_WORKER_MAX_CONCURRENT` | `1` | Must remain `1` until execution lock scope supports concurrency |
| `GOMIGRATE_WORKER_SHUTDOWN_TIMEOUT` | `2m` | Grace period before active job contexts are cancelled |

`FinalizeTimeout` is currently an internal five-second bound for heartbeat and
job-state writes. Run only one worker process in this release; the singleton
advisory lock enforces that constraint even if multiple processes are started.
As of Stage 7.5, the HTTP API uses the queued creation methods; the legacy
synchronous service methods remain available for compatibility and tests.

## Lease safety hardening

`Complete`, `Fail`, and `RequireReconciliation` now require both the matching
worker ID and an unexpired lease. A worker whose lease has elapsed cannot
finalize a job even if no other worker has claimed it yet.


## Stage 7.5 — Asynchronous REST API

The migration execution and recovery POST endpoints enqueue durable work and
return `202 Accepted` only after the execution row, operation rows, and job
have been committed by the same metadata transaction.

### Initial execution

`POST /api/v1/migration-plans/{id}/execute`

- Validates the persisted plan.
- Uses `CreateQueued` to atomically create the INITIAL execution and EXECUTE job.
- Returns the execution with status `PENDING`.
- Sets `Location: /api/v1/migration-executions/{execution_id}` and `Retry-After: 2`.
- Does not run migration DDL in the HTTP request.

### Recovery execution

`POST /api/v1/migration-executions/{id}/recover`

- Validates the FAILED recovery source and performs a read-only eligibility assessment.
- Uses `CreateRecoveryQueued` to atomically create the RECOVERY execution and RECOVER job.
- Returns the new recovery execution with status `PENDING`, preserving `recovery_of_execution_id`.
- The worker repeats the full schema reconciliation under the validation database advisory lock before executing any DDL.

### Status polling

`GET /api/v1/migration-executions/{id}` remains the status endpoint. Clients should
follow the `Location` header and poll until the execution reaches `COMPLETED`,
`FAILED`, or `CANCELLED`. `PENDING` means queued or awaiting worker processing;
`RUNNING` means a worker has started it.

No new database migration is introduced in Stage 7.5. The durable queue uses
migration 007 (`migration_jobs`).


### Example client flow

```http
POST /api/v1/migration-plans/17/execute
```

Successful enqueue response:

```http
HTTP/1.1 202 Accepted
Location: /api/v1/migration-executions/104
Retry-After: 2
Content-Type: application/json
```

The JSON body is an acceptance receipt containing `execution_id`, `plan_id`,
`status`, `execution_kind`, and `status_url` (plus recovery lineage for recovery
requests). Its initial `status` is `"PENDING"`.

Poll the `Location` resource:

```http
GET /api/v1/migration-executions/104
```

The client should stop polling when status is `COMPLETED`, `FAILED`, or
`CANCELLED`. The API does not promise an exact completion time.

A recovery request follows the same pattern:

```http
POST /api/v1/migration-executions/91/recover
```

The returned execution has `"execution_kind": "RECOVERY"` and
`"recovery_of_execution_id": 91`.

### Error behavior

- `400 Bad Request`: invalid plan or execution ID.
- `404 Not Found`: plan or recovery source does not exist.
- `409 Conflict`: plan already claimed, recovery source is not eligible,
  recovery is blocked by schema reconciliation, or another execution is active.
- `503 Service Unavailable`: queued repository capability is unavailable.
- `500 Internal Server Error`: unexpected persistence or service failure.

A `202 Accepted` response means the execution and job were durably committed;
it does not mean the migration has completed or is guaranteed to succeed.


### Failed execution safety

A job is not treated as an ordinary terminal failure merely because its
execution row says `FAILED`. If any persisted operation is still `RUNNING` or
has status `FAILED`, DDL may have been attempted or metadata may have failed
after DDL committed. The worker marks the job `RECONCILIATION_REQUIRED` and
blocks later queue claims. Only a failed/cancelled execution with no uncertain
operation state can be finalized as an ordinary failed job.
