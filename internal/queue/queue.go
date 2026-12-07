// Package queue is a durable job queue on PostgreSQL and the worker that
// processes it. Jobs are claimed without collisions, held under a lease,
// retried with backoff and recovered when a worker dies. The queue knows
// nothing about what a job means: callers register a handler per kind.
package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// LeaseDuration is how long a claim holds a job before another worker may
	// take it. It matches the investigation timeout.
	LeaseDuration = 10 * time.Minute
	// MaxAttempts is how many times a job is tried before it fails for good.
	MaxAttempts = 3
	// MaxErrorLength bounds the error text kept on a job.
	MaxErrorLength = 1024

	defaultTimeout = 5 * time.Second
	// maxLeaseMargin caps how long before the lease ends the handler is cancelled.
	maxLeaseMargin = 10 * time.Second
)

// backoff is the wait before the next attempt, indexed by the attempt that
// just failed. With three attempts only the first two values are used; the
// third is the next step of the schedule if the limit is ever raised.
var backoff = []time.Duration{10 * time.Second, 30 * time.Second, 90 * time.Second}

type Status string

const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
)

var (
	ErrNotFound = errors.New("job not found")
	// ErrIdempotencyConflict means the key was already used for another kind of job.
	ErrIdempotencyConflict = errors.New("idempotency key conflict")
)

type Job struct {
	ID      string
	Kind    string
	Payload json.RawMessage
	Status  Status
	// Attempt is how many times the job has been claimed.
	Attempt        int
	RunAfter       time.Time
	StartedAt      time.Time
	CompletedAt    time.Time
	LeaseExpiresAt time.Time
	LastError      string
}

type EnqueueParams struct {
	Kind string
	// Payload is anything that marshals to JSON; nil means an empty object.
	Payload any
	// IdempotencyKey, when set, makes a repeated enqueue return the existing job.
	IdempotencyKey string
}

type Options struct {
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// Logger defaults to a discarding logger.
	Logger *slog.Logger
	// Timeout bounds every database operation; defaults to 5 seconds.
	Timeout time.Duration
	// LeaseDuration overrides the default lease; meant for tests.
	LeaseDuration time.Duration
}

type Queue struct {
	pool    *pgxpool.Pool
	now     func() time.Time
	log     *slog.Logger
	timeout time.Duration
	lease   time.Duration
}

func New(pool *pgxpool.Pool, opts Options) *Queue {
	q := &Queue{pool: pool, now: opts.Now, log: opts.Logger, timeout: opts.Timeout, lease: opts.LeaseDuration}
	if q.now == nil {
		q.now = time.Now
	}
	if q.log == nil {
		q.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if q.timeout <= 0 {
		q.timeout = defaultTimeout
	}
	if q.lease <= 0 {
		q.lease = LeaseDuration
	}
	return q
}

// querier is satisfied by the pool and by a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const jobColumns = `id::text, kind, payload, status, attempt, run_after,
	started_at, completed_at, lease_expires_at, last_error`

func scanJob(row pgx.Row) (Job, error) {
	var j Job
	var status string
	var started, completed, leaseEnd *time.Time
	if err := row.Scan(&j.ID, &j.Kind, &j.Payload, &status, &j.Attempt, &j.RunAfter,
		&started, &completed, &leaseEnd, &j.LastError); err != nil {
		return Job{}, err
	}
	j.Status = Status(status)
	if started != nil {
		j.StartedAt = *started
	}
	if completed != nil {
		j.CompletedAt = *completed
	}
	if leaseEnd != nil {
		j.LeaseExpiresAt = *leaseEnd
	}
	return j, nil
}

// Enqueue adds a pending job and returns it at once.
func (q *Queue) Enqueue(ctx context.Context, p EnqueueParams) (Job, error) {
	return q.enqueue(ctx, q.pool, p)
}

// EnqueueTx adds the job inside the caller's transaction, so the job exists if
// and only if the caller's own records do.
func (q *Queue) EnqueueTx(ctx context.Context, tx pgx.Tx, p EnqueueParams) (Job, error) {
	return q.enqueue(ctx, tx, p)
}

func (q *Queue) enqueue(ctx context.Context, db querier, p EnqueueParams) (Job, error) {
	if p.Kind == "" {
		return Job{}, errors.New("a job needs a kind")
	}
	payload := []byte("{}")
	if p.Payload != nil {
		var err error
		if payload, err = json.Marshal(p.Payload); err != nil {
			return Job{}, fmt.Errorf("encoding the job payload: %w", err)
		}
	}
	var key any // NULL when there is no idempotency key
	if p.IdempotencyKey != "" {
		key = p.IdempotencyKey
	}

	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	now := q.now()
	job, err := scanJob(db.QueryRow(ctx, `
		INSERT INTO jobs (kind, payload, status, run_after, created_at, idempotency_key)
		VALUES ($1, $2, 'pending', $3, $3, $4)
		ON CONFLICT (idempotency_key) DO NOTHING
		RETURNING `+jobColumns, p.Kind, payload, now, key))
	if errors.Is(err, pgx.ErrNoRows) && p.IdempotencyKey != "" {
		existing, lookupErr := scanJob(db.QueryRow(ctx,
			`SELECT `+jobColumns+` FROM jobs WHERE idempotency_key = $1`, p.IdempotencyKey))
		if lookupErr != nil {
			return Job{}, fmt.Errorf("finding the job for the idempotency key: %w", lookupErr)
		}
		if existing.Kind != p.Kind {
			return Job{}, fmt.Errorf("%w: the idempotency key belongs to a %q job, not %q",
				ErrIdempotencyConflict, existing.Kind, p.Kind)
		}
		q.log.Info("job already enqueued", "job_id", existing.ID, "kind", existing.Kind)
		return existing, nil
	}
	if err != nil {
		return Job{}, fmt.Errorf("enqueueing job: %w", err)
	}
	q.log.Info("job enqueued", "job_id", job.ID, "kind", job.Kind)
	return job, nil
}

// Get returns a job's current state, or ErrNotFound.
func (q *Queue) Get(ctx context.Context, id string) (Job, error) {
	if _, err := uuid.Parse(id); err != nil {
		return Job{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	job, err := scanJob(q.pool.QueryRow(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("reading job: %w", err)
	}
	return job, nil
}

// claimed is a job held under a lease, with the token that proves the hold.
type claimed struct {
	Job
	token string
}

func newLeaseToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the system random source failing is not recoverable
	}
	return hex.EncodeToString(b)
}

// failExhausted fails running jobs whose lease expired with no attempts left,
// so they do not stay running forever.
func (q *Queue) failExhausted(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	now := q.now()
	rows, err := q.pool.Query(ctx, `
		UPDATE jobs SET status = 'failed', completed_at = $1, last_error = $2,
		       lease_expires_at = NULL, lease_token = NULL, leased_by = NULL
		WHERE status = 'running' AND lease_expires_at <= $1 AND attempt >= $3
		RETURNING id::text, kind, attempt`,
		now, "lease expired after the last attempt", MaxAttempts)
	if err != nil {
		return fmt.Errorf("failing exhausted jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, kind string
		var attempt int
		if err := rows.Scan(&id, &kind, &attempt); err != nil {
			return fmt.Errorf("reading exhausted job: %w", err)
		}
		q.log.Warn("job failed: lease expired after the last attempt", "job_id", id, "kind", kind, "attempt", attempt)
	}
	return rows.Err()
}

// claim atomically takes the oldest eligible job of one of the given kinds:
// pending and due, or running with an expired lease and attempts left. Claims
// by concurrent workers never collide because locked rows are skipped.
func (q *Queue) claim(ctx context.Context, kinds []string, workerID string) (claimed, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	now := q.now()
	token := newLeaseToken()
	job, err := scanJob(q.pool.QueryRow(ctx, `
		WITH next AS (
			SELECT id FROM jobs
			WHERE kind = ANY($1)
			  AND ((status = 'pending' AND run_after <= $2)
			    OR (status = 'running' AND lease_expires_at <= $2 AND attempt < $6))
			ORDER BY run_after, created_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		UPDATE jobs j SET status = 'running', attempt = j.attempt + 1, started_at = $2,
		       completed_at = NULL, lease_expires_at = $3, lease_token = $4, leased_by = $5
		FROM next WHERE j.id = next.id
		RETURNING `+qualified("j", jobColumns),
		kinds, now, now.Add(q.lease), token, workerID, MaxAttempts))
	if errors.Is(err, pgx.ErrNoRows) {
		return claimed{}, false, nil
	}
	if err != nil {
		return claimed{}, false, fmt.Errorf("claiming a job: %w", err)
	}
	return claimed{Job: job, token: token}, true, nil
}

// qualified prefixes each column of a comma-separated list with a table alias.
func qualified(alias, columns string) string {
	parts := strings.Split(columns, ",")
	for i, p := range parts {
		parts[i] = alias + "." + strings.TrimSpace(p)
	}
	return strings.Join(parts, ", ")
}

// complete marks the job completed, but only for the holder of the current
// lease. It reports whether this claim still owned the job.
func (q *Queue) complete(ctx context.Context, c claimed) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	tag, err := q.pool.Exec(ctx, `
		UPDATE jobs SET status = 'completed', completed_at = $3, last_error = '',
		       lease_expires_at = NULL, lease_token = NULL, leased_by = NULL
		WHERE id = $1 AND lease_token = $2 AND status = 'running'`, c.ID, c.token, q.now())
	if err != nil {
		return false, fmt.Errorf("completing job: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// fail records a failed attempt, again only for the holder of the current
// lease. A permanent failure, or the last attempt, ends the job; otherwise it
// goes back to pending to run again after the backoff. It reports whether this
// claim still owned the job and whether the job was retried.
func (q *Queue) fail(ctx context.Context, c claimed, cause error, permanent bool) (owned, retried bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()
	message := truncate(cause.Error(), MaxErrorLength)
	now := q.now()

	if permanent || c.Attempt >= MaxAttempts {
		tag, err := q.pool.Exec(ctx, `
			UPDATE jobs SET status = 'failed', completed_at = $3, last_error = $4,
			       lease_expires_at = NULL, lease_token = NULL, leased_by = NULL
			WHERE id = $1 AND lease_token = $2 AND status = 'running'`, c.ID, c.token, now, message)
		if err != nil {
			return false, false, fmt.Errorf("failing job: %w", err)
		}
		return tag.RowsAffected() == 1, false, nil
	}

	retryAt := now.Add(backoff[min(c.Attempt, len(backoff))-1])
	tag, err := q.pool.Exec(ctx, `
		UPDATE jobs SET status = 'pending', run_after = $3, last_error = $4,
		       lease_expires_at = NULL, lease_token = NULL, leased_by = NULL
		WHERE id = $1 AND lease_token = $2 AND status = 'running'`, c.ID, c.token, retryAt, message)
	if err != nil {
		return false, false, fmt.Errorf("scheduling a retry: %w", err)
	}
	return tag.RowsAffected() == 1, true, nil
}

// truncate shortens s to at most limit bytes without splitting a character.
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && s[cut]&0xC0 == 0x80 { // do not stop inside a multi-byte character
		cut--
	}
	return s[:cut]
}

// handlerBudget is how long a handler may run: the lease minus a margin, so it
// is cancelled before another worker could take the job.
func (q *Queue) handlerBudget() time.Duration {
	margin := q.lease / 10
	if margin > maxLeaseMargin {
		margin = maxLeaseMargin
	}
	return q.lease - margin
}
