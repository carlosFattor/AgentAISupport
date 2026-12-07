package queue

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"sync"
	"time"
)

// Handler runs one attempt of a job. Return nil on success, an error for a
// transient failure (retried with backoff) or Permanent(err) to fail at once.
// The job carries the attempt number so a handler can make its side effects
// idempotent. The context is cancelled shortly before the lease ends.
type Handler func(ctx context.Context, job Job) error

type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

// Permanent marks a failure as not worth retrying, such as invalid input.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return &permanentError{err: err}
}

type WorkerConfig struct {
	// ID names the worker in logs and on claimed jobs; defaults to "worker".
	ID string
	// Concurrency is how many jobs Run processes at once; defaults to 1.
	Concurrency int
	// PollInterval is how long an idle loop waits before looking again; defaults to 2 seconds.
	PollInterval time.Duration
	// ShutdownGrace is how long Run waits for running handlers after it is
	// stopped; defaults to 30 seconds. Jobs still running after that are
	// recovered by lease expiry.
	ShutdownGrace time.Duration
}

// Worker claims and runs jobs of the kinds it has handlers for.
type Worker struct {
	q   *Queue
	cfg WorkerConfig

	mu       sync.RWMutex
	handlers map[string]Handler
}

func NewWorker(q *Queue, cfg WorkerConfig) *Worker {
	if cfg.ID == "" {
		cfg.ID = "worker"
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.ShutdownGrace <= 0 {
		cfg.ShutdownGrace = 30 * time.Second
	}
	return &Worker{q: q, cfg: cfg, handlers: map[string]Handler{}}
}

// Register sets the handler for a job kind. The worker claims only kinds it
// has a handler for.
func (w *Worker) Register(kind string, h Handler) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.handlers[kind] = h
}

func (w *Worker) handlerFor(kind string) Handler {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.handlers[kind]
}

// kinds lists the job kinds this worker has handlers for.
func (w *Worker) kinds() []string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	kinds := make([]string, 0, len(w.handlers))
	for k := range w.handlers {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	return kinds
}

// RunOnce claims and processes at most one job and reports whether it did any
// work. Only the claim itself is bound to ctx: once a job is claimed it is run
// and its result recorded even if ctx is cancelled, so a shutdown never
// abandons a job half-recorded.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	kinds := w.kinds()
	if len(kinds) == 0 {
		return false, nil
	}
	if err := w.q.failExhausted(ctx); err != nil {
		return false, err
	}
	c, ok, err := w.q.claim(ctx, kinds, w.cfg.ID)
	if err != nil || !ok {
		return false, err
	}
	w.process(context.WithoutCancel(ctx), c)
	return true, nil
}

func (w *Worker) process(ctx context.Context, c claimed) {
	log := w.q.log.With("job_id", c.ID, "kind", c.Kind, "attempt", c.Attempt, "worker", w.cfg.ID)
	log.Info("job claimed", "lease_expires_at", c.LeaseExpiresAt)

	err := w.run(ctx, w.handlerFor(c.Kind), c.Job)

	switch {
	case err == nil:
		owned, cerr := w.q.complete(ctx, c)
		switch {
		case cerr != nil:
			log.Error("recording completion failed", "error", cerr)
		case !owned:
			log.Warn("job lease lost: the result was discarded")
		default:
			log.Info("job completed")
		}
	default:
		permanent := isPermanent(err)
		owned, retried, ferr := w.q.fail(ctx, c, err, permanent)
		switch {
		case ferr != nil:
			log.Error("recording failure failed", "error", ferr)
		case !owned:
			log.Warn("job lease lost: the failure was discarded")
		case retried:
			log.Warn("job attempt failed, will retry", "error", truncate(err.Error(), MaxErrorLength))
		default:
			log.Error("job failed", "error", truncate(err.Error(), MaxErrorLength), "permanent", permanent)
		}
	}
}

// run calls the handler with a deadline short of the lease and turns a panic
// into an ordinary transient failure.
func (w *Worker) run(ctx context.Context, h Handler, job Job) (err error) {
	ctx, cancel := context.WithTimeout(ctx, w.q.handlerBudget())
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			// Only the type is kept: the value can carry payload or secrets, and
			// it would end up in last_error and the logs. The stack shows where.
			w.q.log.Error("handler panicked", "job_id", job.ID, "kind", job.Kind,
				"panic_type", fmt.Sprintf("%T", r), "stack", string(debug.Stack()))
			err = fmt.Errorf("handler panic (%T)", r)
		}
	}()
	return h(ctx, job)
}

func isPermanent(err error) bool {
	var p *permanentError
	return errors.As(err, &p)
}

// Run processes jobs with the configured concurrency until ctx is cancelled,
// then waits up to ShutdownGrace for running handlers. Jobs still running
// after that stay leased and are recovered when the lease expires.
func (w *Worker) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	for range w.cfg.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.loop(ctx)
		}()
	}

	<-ctx.Done()
	finished := make(chan struct{})
	go func() {
		wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(w.cfg.ShutdownGrace):
		w.q.log.Warn("shutdown grace period over: running jobs stay leased until the lease expires", "worker", w.cfg.ID)
	}
	return nil
}

func (w *Worker) loop(ctx context.Context) {
	for ctx.Err() == nil {
		did, err := w.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			w.q.log.Error("worker iteration failed", "worker", w.cfg.ID, "error", err)
		}
		if did {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(w.cfg.PollInterval):
		}
	}
}
