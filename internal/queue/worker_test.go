package queue_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/queue"
)

// blocker is a handler that holds its lease until the test releases it.
type blocker struct {
	started chan queue.Job
	release chan error
}

func newBlocker() *blocker {
	return &blocker{started: make(chan queue.Job, 8), release: make(chan error, 8)}
}

func (b *blocker) handler(_ context.Context, j queue.Job) error {
	b.started <- j
	return <-b.release
}

// runInBackground runs one job on a goroutine and returns a function that waits for it.
func runInBackground(t *testing.T, w *queue.Worker) (wait func()) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if _, err := w.RunOnce(context.Background()); err != nil {
			t.Errorf("RunOnce: %v", err)
		}
	}()
	return wg.Wait
}

func waitStarted(t *testing.T, b *blocker) queue.Job {
	t.Helper()
	select {
	case j := <-b.started:
		return j
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never started")
		return queue.Job{}
	}
}

func TestAJobWhoseLeaseExpiredIsRecoveredAsANewAttempt(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")
	a := newBlocker()
	waitA := runInBackground(t, r.worker("a", map[string]queue.Handler{"slow": a.handler}))

	first := waitStarted(t, a)
	if first.Attempt != 1 {
		t.Fatalf("first claim attempt = %d, want 1", first.Attempt)
	}
	if got := r.get(job.ID); got.Status != queue.StatusRunning || got.LeaseExpiresAt.IsZero() {
		t.Fatalf("a claimed job = %+v, want running with a lease", got)
	}

	// Worker A "crashes": nothing renews its lease, so after ten minutes it is up for grabs.
	r.clock.Advance(queue.LeaseDuration + time.Second)
	var attempts []int
	b := r.worker("b", map[string]queue.Handler{"slow": func(_ context.Context, j queue.Job) error {
		attempts = append(attempts, j.Attempt)
		return nil
	}})
	if !r.mustRun(b) {
		t.Fatal("worker b should have recovered the job")
	}
	if got := r.get(job.ID); got.Status != queue.StatusCompleted || got.Attempt != 2 {
		t.Fatalf("job = %+v, want completed on attempt 2", got)
	}
	if len(attempts) != 1 || attempts[0] != 2 {
		t.Fatalf("recovery attempts = %v, want [2]", attempts)
	}

	// Worker A wakes up and reports success late: it no longer owns the job.
	a.release <- nil
	waitA()
	if got := r.get(job.ID); got.Status != queue.StatusCompleted || got.Attempt != 2 {
		t.Fatalf("a stale success changed the job: %+v", got)
	}
}

func TestAStaleWorkerCannotFailAJobAnotherWorkerTookOver(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")
	a := newBlocker()
	waitA := runInBackground(t, r.worker("a", map[string]queue.Handler{"slow": a.handler}))
	waitStarted(t, a)

	r.clock.Advance(queue.LeaseDuration + time.Second)
	b := newBlocker()
	waitB := runInBackground(t, r.worker("b", map[string]queue.Handler{"slow": b.handler}))
	waitStarted(t, b)

	a.release <- errors.New("late failure from the stale worker")
	waitA()
	got := r.get(job.ID)
	if got.Status != queue.StatusRunning || got.Attempt != 2 || got.LastError != "" {
		t.Fatalf("a stale failure changed the job owned by worker b: %+v", got)
	}

	b.release <- nil
	waitB()
	if got := r.get(job.ID); got.Status != queue.StatusCompleted {
		t.Fatalf("job = %+v, want completed by worker b", got)
	}
}

func TestALeaseThatExpiresOnTheLastAttemptFailsTheJob(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")

	blockers := []*blocker{newBlocker(), newBlocker(), newBlocker()}
	var waits []func()
	for i, b := range blockers {
		waits = append(waits, runInBackground(t, r.worker(string(rune('a'+i)), map[string]queue.Handler{"slow": b.handler})))
		if got := waitStarted(t, b); got.Attempt != i+1 {
			t.Fatalf("claim %d has attempt %d", i+1, got.Attempt)
		}
		r.clock.Advance(queue.LeaseDuration + time.Second)
	}

	// The third lease expired too: there are no attempts left, so no fourth claim.
	if r.mustRun(r.worker("d", map[string]queue.Handler{"slow": ok})) {
		t.Fatal("a job out of attempts must not be claimed again")
	}
	got := r.get(job.ID)
	if got.Status != queue.StatusFailed || got.Attempt != 3 || !strings.Contains(got.LastError, "lease expired") {
		t.Fatalf("job = %+v, want failed on attempt 3 with a lease-expired reason", got)
	}

	for i, b := range blockers {
		b.release <- nil
		waits[i]()
	}
	if got := r.get(job.ID); got.Status != queue.StatusFailed {
		t.Fatalf("late results from stale workers changed the job: %+v", got)
	}
}

func TestTransientFailuresRetryWithBackoffThenFail(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("flaky")
	var attempts []int
	w := r.worker("w", map[string]queue.Handler{"flaky": func(_ context.Context, j queue.Job) error {
		attempts = append(attempts, j.Attempt)
		return errors.New("upstream timed out")
	}})

	t0 := r.clock.Now()
	if !r.mustRun(w) {
		t.Fatal("attempt 1 should run")
	}
	got := r.get(job.ID)
	if got.Status != queue.StatusPending || got.Attempt != 1 || !got.RunAfter.Equal(t0.Add(10*time.Second)) ||
		got.LastError != "upstream timed out" {
		t.Fatalf("after attempt 1: %+v, want pending, retry at +10s, error recorded", got)
	}

	r.clock.Advance(9 * time.Second)
	if r.mustRun(w) {
		t.Fatal("the retry must not be claimable before its time")
	}
	r.clock.Advance(time.Second)
	if !r.mustRun(w) {
		t.Fatal("attempt 2 should run at +10s")
	}
	t1 := r.clock.Now()
	got = r.get(job.ID)
	if got.Status != queue.StatusPending || got.Attempt != 2 || !got.RunAfter.Equal(t1.Add(30*time.Second)) {
		t.Fatalf("after attempt 2: %+v, want pending, retry 30s later", got)
	}

	r.clock.Advance(29 * time.Second)
	if r.mustRun(w) {
		t.Fatal("the second retry must wait the full 30s")
	}
	r.clock.Advance(time.Second)
	if !r.mustRun(w) {
		t.Fatal("attempt 3 should run")
	}
	got = r.get(job.ID)
	if got.Status != queue.StatusFailed || got.Attempt != 3 || got.LastError != "upstream timed out" || got.CompletedAt.IsZero() {
		t.Fatalf("after attempt 3: %+v, want failed with the last error", got)
	}

	r.clock.Advance(24 * time.Hour)
	if r.mustRun(w) {
		t.Fatal("a failed job must never be retried")
	}
	if len(attempts) != 3 || attempts[0] != 1 || attempts[1] != 2 || attempts[2] != 3 {
		t.Fatalf("handler saw attempts %v, want [1 2 3]", attempts)
	}
}

func TestAPermanentFailureFailsImmediately(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("strict")
	w := r.worker("w", map[string]queue.Handler{"strict": func(context.Context, queue.Job) error {
		return queue.Permanent(errors.New("invalid input"))
	}})

	r.mustRun(w)
	got := r.get(job.ID)
	if got.Status != queue.StatusFailed || got.Attempt != 1 || !strings.Contains(got.LastError, "invalid input") {
		t.Fatalf("job = %+v, want failed on attempt 1 with the reason", got)
	}
}

func TestAPanickingHandlerIsATransientFailure(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("risky")
	calls := 0
	w := r.worker("w", map[string]queue.Handler{"risky": func(context.Context, queue.Job) error {
		calls++
		if calls == 1 {
			panic("boom")
		}
		return nil
	}})

	r.mustRun(w) // must not crash the worker
	if got := r.get(job.ID); got.Status != queue.StatusPending || !strings.Contains(got.LastError, "panic") {
		t.Fatalf("after the panic: %+v, want pending with a panic note", got)
	}
	r.clock.Advance(10 * time.Second)
	r.mustRun(w)
	if got := r.get(job.ID); got.Status != queue.StatusCompleted || got.Attempt != 2 || got.LastError != "" {
		t.Fatalf("after the retry: %+v, want completed on attempt 2", got)
	}
}

func TestRecordedErrorsAreTruncated(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("verbose")
	w := r.worker("w", map[string]queue.Handler{"verbose": func(context.Context, queue.Job) error {
		return errors.New(strings.Repeat("x", 5000))
	}})

	r.mustRun(w)
	if got := r.get(job.ID); len(got.LastError) == 0 || len(got.LastError) > queue.MaxErrorLength {
		t.Fatalf("recorded error has %d bytes, want 1 to %d", len(got.LastError), queue.MaxErrorLength)
	}
}

func TestTheHandlerIsCancelledBeforeItsLeaseEnds(t *testing.T) {
	r := newRig(t, func(o *queue.Options) { o.LeaseDuration = 500 * time.Millisecond })
	job := r.enqueue("runaway")
	var elapsed time.Duration
	w := r.worker("w", map[string]queue.Handler{"runaway": func(ctx context.Context, _ queue.Job) error {
		start := time.Now()
		<-ctx.Done()
		elapsed = time.Since(start)
		return ctx.Err()
	}})

	r.mustRun(w)
	if elapsed <= 0 || elapsed >= 500*time.Millisecond {
		t.Fatalf("handler was cancelled after %v, want before the 500ms lease ends", elapsed)
	}
	if got := r.get(job.ID); got.Status != queue.StatusPending || !strings.Contains(got.LastError, "deadline") {
		t.Fatalf("job = %+v, want a transient failure to retry", got)
	}
}

func TestStateChangesAreLoggedWithTheJobIdKindAndAttempt(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("echo")
	r.mustRun(r.worker("w", map[string]queue.Handler{"echo": ok}))

	logs := r.logs.String()
	for _, want := range []string{"job_id=" + job.ID, "kind=echo", "attempt=1"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs do not contain %q:\n%s", want, logs)
		}
	}
}

func TestRunProcessesJobsConcurrentlyUntilStopped(t *testing.T) {
	r := newRig(t)
	ids := make([]string, 6)
	for i := range ids {
		ids[i] = r.enqueue("count").ID
	}
	w := queue.NewWorker(r.queue, queue.WorkerConfig{ID: "loop", Concurrency: 3, PollInterval: 10 * time.Millisecond})
	w.Register("count", ok)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for _, id := range ids {
		for r.get(id).Status != queue.StatusCompleted {
			if time.Now().After(deadline) {
				t.Fatalf("job %s was not processed in time", id)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v after a clean stop", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestShutdownLetsARunningJobFinishWithinTheGracePeriod(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")
	b := newBlocker()
	w := queue.NewWorker(r.queue, queue.WorkerConfig{ID: "w", PollInterval: 10 * time.Millisecond, ShutdownGrace: 5 * time.Second})
	w.Register("slow", b.handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitStarted(t, b)

	cancel() // shutdown while the handler is mid-flight
	time.Sleep(50 * time.Millisecond)
	b.release <- nil
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v", err)
	}
	if got := r.get(job.ID); got.Status != queue.StatusCompleted {
		t.Fatalf("job = %+v, want completed: shutdown must not abort or lose a running job", got)
	}
}

func TestAJobStillRunningAfterTheGracePeriodIsRecoveredByLeaseExpiry(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")
	b := newBlocker()
	w := queue.NewWorker(r.queue, queue.WorkerConfig{ID: "w", PollInterval: 10 * time.Millisecond, ShutdownGrace: 100 * time.Millisecond})
	w.Register("slow", b.handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	waitStarted(t, b)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run must return once the grace period is over")
	}

	if got := r.get(job.ID); got.Status != queue.StatusRunning {
		t.Fatalf("job = %+v, want it left running", got)
	}
	r.clock.Advance(queue.LeaseDuration + time.Second)
	if !r.mustRun(r.worker("next", map[string]queue.Handler{"slow": ok})) {
		t.Fatal("another worker should recover the abandoned job")
	}
	if got := r.get(job.ID); got.Status != queue.StatusCompleted || got.Attempt != 2 {
		t.Fatalf("job = %+v, want completed on attempt 2", got)
	}
	b.release <- nil // let the abandoned goroutine finish
}

func TestAStaleWorkerCannotCompleteAJobAnotherWorkerFailedOrFinished(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("slow")
	a := newBlocker()
	waitA := runInBackground(t, r.worker("a", map[string]queue.Handler{"slow": a.handler}))
	waitStarted(t, a)

	// Worker b takes over and fails permanently; the job is final.
	r.clock.Advance(queue.LeaseDuration + time.Second)
	r.mustRun(r.worker("b", map[string]queue.Handler{"slow": func(context.Context, queue.Job) error {
		return queue.Permanent(errors.New("bad input"))
	}}))

	a.release <- nil // the stale worker now reports success
	waitA()
	if got := r.get(job.ID); got.Status != queue.StatusFailed || got.LastError != "bad input" {
		t.Fatalf("a stale success overwrote the result of the current owner: %+v", got)
	}
}

func TestAPanicValueNeverReachesTheRecordedErrorOrTheLogs(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("risky")
	w := r.worker("w", map[string]queue.Handler{"risky": func(context.Context, queue.Job) error {
		panic("super-secret-token-123")
	}})

	r.mustRun(w)
	got := r.get(job.ID)
	if !strings.Contains(got.LastError, "panic") {
		t.Fatalf("last error = %q, want it to say the handler panicked", got.LastError)
	}
	if strings.Contains(got.LastError, "super-secret-token-123") || strings.Contains(r.logs.String(), "super-secret-token-123") {
		t.Fatal("the panic value must not be stored or logged: it can carry payload or secrets")
	}
}
