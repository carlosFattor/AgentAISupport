# Etapa 2 (slice 3): job queue and worker

Spec: #5. A durable job queue on PostgreSQL and the worker that processes it. It is generic: it knows nothing about investigations. A feature registers a handler for a job **kind**, and the queue takes care of claiming, leases, retries and recovery.

## How a job moves

```mermaid
stateDiagram-v2
    [*] --> pending: Enqueue
    pending --> running: claimed (attempt + 1, lease 10 min)
    running --> completed: handler succeeds
    running --> pending: transient failure, retry after backoff
    running --> failed: permanent failure, or third failed attempt
    running --> running: lease expired, claimed again by another worker (attempt + 1)
    running --> failed: lease expired on the last attempt
    completed --> [*]
    failed --> [*]
```

| Rule | Value |
| --- | --- |
| Attempts per job | 3, each restarting from scratch |
| Backoff after a failed attempt | 10 s after the first, 30 s after the second |
| Lease | 10 minutes; the handler's context is cancelled shortly before it ends |
| Permanent failure | `queue.Permanent(err)` fails the job at once |
| Panic in a handler | recovered and treated as a transient failure; only the panic's type is recorded and logged (the value can carry secrets), plus the stack in the logs |
| Recorded error | truncated to 1024 bytes; handlers must not put secrets in errors |

The glossary lists backoff steps of 10 s, 30 s and 90 s but only three attempts, which allow two waits. The 90 s step is kept in the schedule and is unused unless the attempt limit is raised.

## Guarantees

- **A job is claimed by one worker at a time.** Claiming locks the row and skips rows locked by others, so concurrent workers never collide.
- **Only the current lease holder can finish a job.** Completing or failing a job requires the lease token of the latest claim. A worker whose lease expired and was taken over can no longer overwrite the result. Handlers should still make their side effects idempotent, using the attempt number they receive.
- **A crashed worker does not strand work.** When its lease expires, another worker claims the job as a new attempt. If that was the last attempt, the job becomes `failed` with a lease-expired reason.
- **A job exists if and only if its record does.** `EnqueueTx` joins the caller's transaction, so a rolled-back transaction leaves no orphan job.
- **Enqueueing twice with the same idempotency key returns the same job.**

## Using it

```go
// Enqueue next to the record that needs the job, in the same transaction.
job, err := srv.Queue().EnqueueTx(ctx, tx, queue.EnqueueParams{
    Kind:           "investigation",
    Payload:        map[string]any{"investigation_id": id},
    IdempotencyKey: id,
})

// Register a handler where the process starts its worker.
worker.Register("investigation", func(ctx context.Context, job queue.Job) error {
    // job.Attempt tells which attempt this is. Return nil, an error to retry,
    // or queue.Permanent(err) to fail at once.
    return nil
})
```

`Queue.Get` returns a job's status, attempt, times, lease and last error. A worker claims only the kinds it has handlers for.

## Running

The server starts one worker next to the HTTP server. No handler is registered yet, so it is idle until a feature adds one.

| Variable | Meaning |
| --- | --- |
| `WORKER_CONCURRENCY` | Jobs processed at once (default 1). |
| `WORKER_POLL_INTERVAL` | How long an idle loop waits before looking again (default `2s`). |
| `WORKER_SHUTDOWN_GRACE` | How long shutdown waits for running jobs (default `30s`). |

On shutdown the worker stops claiming and waits up to 30 seconds for running handlers. A running handler is not cancelled by shutdown, only by its lease deadline. Jobs still running after the grace period stay leased and are recovered when the lease expires.

## Known gaps

- **Clock skew.** Lease expiry and retry times use the application clock (injected for tests), not the database clock. With several nodes whose clocks drift, a worker can see a live lease as expired; the lease token still stops the first worker from overwriting the result, but the job may run twice. Run nodes with synchronized clocks.
- **Lease and investigation timeout.** The handler is cancelled 10 seconds before the 10-minute lease ends. The investigation feature must either run its own 10-minute timeout inside that window or ask for a longer lease.
- **Idempotency key.** A repeated key returns the existing job; a different kind under the same key is an error, a different payload is ignored.
- The lease is fixed at 10 minutes and is not renewed. A handler that needs longer is cancelled and retried.
- Old finished jobs are not purged yet.
- There is no limit on queue depth, per-user concurrency or start rate; those belong to the investigation feature.
- No metrics or tracing yet.

## Tests

`go test ./internal/queue/` runs against a real PostgreSQL container (Docker required) with a controllable clock and a test handler that succeeds, fails, panics or blocks on demand. The PostgreSQL helper is shared with the server tests through the `testkit` package.
