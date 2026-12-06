package controller

import (
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The harness the core's beat and transfer tests share: a migrated database
// with a catalog, a queue and an injected clock. heyarr's beat tests
// (internal/app/heyarr/mediasvc) carry their own copy, since tests cannot share
// unexported helpers across packages.

const beatStamp = "2026-08-01T00:00:00Z"

type movableClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *movableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *movableClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type beatHarness struct {
	db    *sqlite.DB
	cat   *catalog.Catalog
	queue *jobs.Queue
	clock *movableClock
}

func newBeatHarness(t *testing.T) *beatHarness {
	t.Helper()
	db := testdb.Migrated(t)
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: "test", PeerSite: "test-site",
	})
	if err != nil {
		t.Fatal(err)
	}
	queue, err := jobs.New(jobs.Options{Writer: db.Writer(), Reader: db.Reader(), Events: eventLog})
	if err != nil {
		t.Fatal(err)
	}

	h := &beatHarness{
		db: db, cat: cat, queue: queue,
		clock: &movableClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)},
	}
	h.exec(t, `INSERT INTO quality_profiles
		(id, name, description, accept, prefer, terminal, seeded, created_at, updated_at)
		VALUES ('q1', 'living-room', '', '[]', '[]', '[]', 1, ?, ?)`, beatStamp, beatStamp)
	return h
}

func (h *beatHarness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := h.db.Writer().Exec(query, args...); err != nil {
		t.Fatalf("seeding (%s): %v", query, err)
	}
}
