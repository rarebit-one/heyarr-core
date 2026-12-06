package mediaworker

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/worker"
)

// A fake job queue and runtime helpers for driving worker.Runtime directly,
// copied from internal/worker's runtime_test.go: tests cannot share unexported
// helpers across packages.

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeQueue is an in-memory stand-in, so the runtime's behaviour is tested
// without a database in the way.
type fakeQueue struct {
	mu        sync.Mutex
	pending   []jobs.Job
	leased    map[string]string // job id -> owner
	completed []string
	failed    map[string]error
	// leaseLostFor makes Heartbeat report the lease gone, simulating a reaped
	// worker.
	leaseLostFor map[string]bool
	heartbeats   map[string]int
	reaps        int
}

func newFakeQueue(js ...jobs.Job) *fakeQueue {
	return &fakeQueue{
		pending:      js,
		leased:       map[string]string{},
		failed:       map[string]error{},
		leaseLostFor: map[string]bool{},
		heartbeats:   map[string]int{},
	}
}

func (q *fakeQueue) Claim(_ context.Context, opts jobs.ClaimOptions) (jobs.Job, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, j := range q.pending {
		if len(opts.Types) > 0 && !contains(opts.Types, j.Type) {
			continue
		}
		if j.RequiredCapability != "" && !contains(opts.Capabilities, j.RequiredCapability) {
			continue
		}
		q.pending = append(q.pending[:i], q.pending[i+1:]...)
		q.leased[j.ID] = opts.Owner
		return j, nil
	}
	return jobs.Job{}, jobs.ErrNoWork
}

func (q *fakeQueue) Heartbeat(_ context.Context, id, owner string, _ time.Duration) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.heartbeats[id]++
	if q.leaseLostFor[id] {
		return jobs.ErrLeaseLost
	}
	if q.leased[id] != owner {
		return jobs.ErrLeaseLost
	}
	return nil
}

func (q *fakeQueue) Complete(_ context.Context, id, owner string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.leased[id] != owner {
		return jobs.ErrLeaseLost
	}
	delete(q.leased, id)
	q.completed = append(q.completed, id)
	return nil
}

func (q *fakeQueue) Fail(_ context.Context, id, owner string, cause error) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.leased[id] != owner {
		return jobs.ErrLeaseLost
	}
	delete(q.leased, id)
	q.failed[id] = cause
	return nil
}

func (q *fakeQueue) ReapExpiredLeases(context.Context) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reaps++
	return 0, nil
}

func (q *fakeQueue) completedIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.completed...)
}

func (q *fakeQueue) failure(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.failed[id]
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func fastConfig(owner string) worker.Config {
	return worker.Config{
		Owner:             owner,
		Slots:             4,
		LeaseTTL:          200 * time.Millisecond,
		HeartbeatInterval: 20 * time.Millisecond,
		PollInterval:      5 * time.Millisecond,
		ReapInterval:      20 * time.Millisecond,
		DrainTimeout:      5 * time.Second,
	}
}

func runFor(t *testing.T, rt *worker.Runtime, until func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && !until() {
		time.Sleep(2 * time.Millisecond)
	}
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if !until() {
		t.Fatal("the condition was never met")
	}
}
