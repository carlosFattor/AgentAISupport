package queue_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/carlosFattor/AgentAISupport/internal/queue"
	"github.com/carlosFattor/AgentAISupport/internal/store"
	"github.com/carlosFattor/AgentAISupport/internal/testkit"
)

func TestMain(m *testing.M) { os.Exit(testkit.Run(m)) }

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// rig is a queue over a real PostgreSQL database with a controllable clock.
type rig struct {
	t     *testing.T
	clock *testkit.Clock
	store *store.Store
	queue *queue.Queue
	logs  *syncBuffer
	url   string
}

func newRig(t *testing.T, mutate ...func(*queue.Options)) *rig {
	t.Helper()
	r := &rig{t: t, clock: testkit.NewClock(), logs: &syncBuffer{}}
	r.url = testkit.NewDatabase(t)
	st, err := store.Open(context.Background(), r.url, 0)
	if err != nil {
		t.Fatalf("opening the store: %v", err)
	}
	t.Cleanup(st.Close)
	r.store = st

	opts := queue.Options{
		Now:    r.clock.Now,
		Logger: slog.New(slog.NewTextHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	for _, m := range mutate {
		m(&opts)
	}
	r.queue = queue.New(st.Pool(), opts)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("logs:\n%s", r.logs.String())
		}
	})
	return r
}

func (r *rig) worker(id string, handlers map[string]queue.Handler) *queue.Worker {
	r.t.Helper()
	w := queue.NewWorker(r.queue, queue.WorkerConfig{ID: id})
	for kind, h := range handlers {
		w.Register(kind, h)
	}
	return w
}

func (r *rig) enqueue(kind string) queue.Job {
	r.t.Helper()
	job, err := r.queue.Enqueue(context.Background(), queue.EnqueueParams{Kind: kind, Payload: map[string]any{"n": 1}})
	if err != nil {
		r.t.Fatalf("enqueue: %v", err)
	}
	return job
}

func (r *rig) get(id string) queue.Job {
	r.t.Helper()
	job, err := r.queue.Get(context.Background(), id)
	if err != nil {
		r.t.Fatalf("get %s: %v", id, err)
	}
	return job
}

func (r *rig) mustRun(w *queue.Worker) bool {
	r.t.Helper()
	did, err := w.RunOnce(context.Background())
	if err != nil {
		r.t.Fatalf("RunOnce: %v", err)
	}
	return did
}

func ok(context.Context, queue.Job) error { return nil }

func TestEnqueueReturnsAPendingJobImmediately(t *testing.T) {
	r := newRig(t)
	job, err := r.queue.Enqueue(context.Background(), queue.EnqueueParams{
		Kind:    "echo",
		Payload: map[string]any{"investigation": "abc"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if job.ID == "" || job.Status != queue.StatusPending || job.Attempt != 0 || job.Kind != "echo" {
		t.Fatalf("job = %+v, want a pending echo job with no attempts", job)
	}

	got := r.get(job.ID)
	var payload map[string]any
	if err := json.Unmarshal(got.Payload, &payload); err != nil || payload["investigation"] != "abc" {
		t.Fatalf("payload = %s (%v), want it stored as given", got.Payload, err)
	}
}

func TestEnqueueCanJoinTheCallersTransaction(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	rolledBack, err := r.store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := r.queue.EnqueueTx(ctx, rolledBack, queue.EnqueueParams{Kind: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rolledBack.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.queue.Get(ctx, orphan.ID); err != queue.ErrNotFound {
		t.Fatalf("a rolled-back enqueue must leave no job, got err=%v", err)
	}

	committed, err := r.store.Pool().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	job, err := r.queue.EnqueueTx(ctx, committed, queue.EnqueueParams{Kind: "echo"})
	if err != nil {
		t.Fatal(err)
	}
	if err := committed.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := r.get(job.ID); got.Status != queue.StatusPending {
		t.Fatalf("committed job = %+v", got)
	}
}

func TestEnqueueWithTheSameIdempotencyKeyReturnsTheExistingJob(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	first, err := r.queue.Enqueue(ctx, queue.EnqueueParams{Kind: "echo", IdempotencyKey: "inv-1"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.queue.Enqueue(ctx, queue.EnqueueParams{Kind: "echo", IdempotencyKey: "inv-1"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := r.queue.Enqueue(ctx, queue.EnqueueParams{Kind: "echo", IdempotencyKey: "inv-2"})
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != first.ID {
		t.Errorf("same key gave job %s, want the existing %s", again.ID, first.ID)
	}
	if other.ID == first.ID {
		t.Error("a different key must create a different job")
	}
}

func TestReusingAnIdempotencyKeyForAnotherKindIsAnError(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.queue.Enqueue(ctx, queue.EnqueueParams{Kind: "echo", IdempotencyKey: "k"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.queue.Enqueue(ctx, queue.EnqueueParams{Kind: "other", IdempotencyKey: "k"}); err == nil {
		t.Fatal("the same key for a different kind must not silently return the old job")
	}
}

func TestEnqueueRejectsAJobWithoutAKind(t *testing.T) {
	r := newRig(t)
	if _, err := r.queue.Enqueue(context.Background(), queue.EnqueueParams{}); err == nil {
		t.Fatal("expected an error for a job without a kind")
	}
}

func TestGetReportsUnknownJobsAsNotFound(t *testing.T) {
	r := newRig(t)
	for _, id := range []string{"00000000-0000-0000-0000-000000000000", "not-a-uuid"} {
		if _, err := r.queue.Get(context.Background(), id); err != queue.ErrNotFound {
			t.Errorf("Get(%q) error = %v, want ErrNotFound", id, err)
		}
	}
}

func TestASuccessfulJobCompletesOnceAndIsNeverClaimedAgain(t *testing.T) {
	r := newRig(t)
	job := r.enqueue("echo")

	var calls []queue.Job
	w := r.worker("w1", map[string]queue.Handler{"echo": func(_ context.Context, j queue.Job) error {
		calls = append(calls, j)
		return nil
	}})

	if !r.mustRun(w) {
		t.Fatal("the worker should have run the job")
	}
	got := r.get(job.ID)
	if got.Status != queue.StatusCompleted || got.Attempt != 1 || got.CompletedAt.IsZero() || got.StartedAt.IsZero() {
		t.Fatalf("job = %+v, want completed on attempt 1 with start and completion times", got)
	}
	if len(calls) != 1 || calls[0].ID != job.ID || calls[0].Attempt != 1 || calls[0].Kind != "echo" {
		t.Fatalf("handler calls = %+v, want one call that sees the job id, kind and attempt 1", calls)
	}

	r.clock.Advance(24 * time.Hour)
	if r.mustRun(w) {
		t.Fatal("a completed job must never be claimed again")
	}
}

func TestAWorkerOnlyClaimsKindsItHandles(t *testing.T) {
	r := newRig(t)
	mine := r.enqueue("echo")
	other := r.enqueue("unknown-kind")
	w := r.worker("w1", map[string]queue.Handler{"echo": ok})

	if !r.mustRun(w) {
		t.Fatal("expected the echo job to run")
	}
	if r.mustRun(w) {
		t.Fatal("the unknown kind must be left for a worker that handles it")
	}
	if got := r.get(mine.ID).Status; got != queue.StatusCompleted {
		t.Errorf("echo job status = %s", got)
	}
	if got := r.get(other.ID); got.Status != queue.StatusPending || got.Attempt != 0 {
		t.Errorf("unknown-kind job = %+v, want untouched", got)
	}
}

func TestRunOnceReportsNoWorkOnAnEmptyQueueOrWithoutHandlers(t *testing.T) {
	r := newRig(t)
	if r.mustRun(r.worker("w1", map[string]queue.Handler{"echo": ok})) {
		t.Error("an empty queue has no work")
	}
	r.enqueue("echo")
	if r.mustRun(r.worker("w2", nil)) {
		t.Error("a worker without handlers must not take work")
	}
}

func TestManyWorkersRunEveryJobExactlyOnce(t *testing.T) {
	r := newRig(t)
	const jobs, workers = 40, 8
	ids := make([]string, jobs)
	for i := range jobs {
		ids[i] = r.enqueue("count").ID
	}

	var mu sync.Mutex
	ran := map[string]int{}
	handler := func(_ context.Context, j queue.Job) error {
		mu.Lock()
		ran[j.ID]++
		mu.Unlock()
		return nil
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		w := r.worker("w"+string(rune('a'+i)), map[string]queue.Handler{"count": handler})
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				did, err := w.RunOnce(context.Background())
				if err != nil {
					t.Errorf("RunOnce: %v", err)
					return
				}
				if !did {
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	for _, id := range ids {
		if ran[id] != 1 {
			t.Errorf("job %s ran %d times, want exactly once", id, ran[id])
		}
		if got := r.get(id); got.Status != queue.StatusCompleted || got.Attempt != 1 {
			t.Errorf("job %s = %+v", id, got)
		}
	}
}
