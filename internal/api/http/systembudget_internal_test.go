package httpapi

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/drift"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// tick returns once the clock has moved past the moment it was called, so a
// read that "took time" is strictly later than one before it, without sleeping.
func tick() time.Time {
	start := time.Now()
	for {
		if now := time.Now(); now.After(start) {
			return now
		}
	}
}

// budgetEvents is an event log head that records the deadline it was read under.
type budgetEvents struct{ deadline time.Time }

func (b *budgetEvents) Latest(ctx context.Context) (int64, error) {
	b.deadline, _ = ctx.Deadline()
	return 7, nil
}

// Each of GET /api/v1/system's reads gets its own probeTimeout, started when
// that read starts (#1006). Under one shared budget, started before the drift
// report, a slow placement read spent the budget and the schema chains, the
// database check and the event head all failed at once.
func TestEverySystemReadHasItsOwnBudget(t *testing.T) {
	db := testdb.Migrated(t)
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	cfg.HTTP.Auth.Enabled = false
	cfg.HTTP.UnixSocket = ""

	var placementDone, chainsDeadline, chainsDone time.Time
	evts := &budgetEvents{}
	srv, err := New(Options{
		Config: cfg, DB: db, Events: evts, Logger: slog.New(slog.DiscardHandler),
		SchemaVersion: 2, KnownSchemaVersion: 2,
		PlacementDrift: func(context.Context) (drift.Placement, error) {
			placementDone = tick()
			return drift.Placement{Status: drift.StatusCurrent}, nil
		},
		SchemaChains: func(ctx context.Context) ([]SchemaChain, error) {
			chainsDeadline, _ = ctx.Deadline()
			chainsDone = tick()
			return []SchemaChain{{Chain: "fabric", Applied: 2, Known: 2, Unapplied: []int64{}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/system", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/system = %d, want 200: %s", rec.Code, rec.Body)
	}

	if chainsDeadline.IsZero() || evts.deadline.IsZero() {
		t.Fatalf("a read ran without a deadline: chains %v, events %v", chainsDeadline, evts.deadline)
	}
	if chainsDeadline.Before(placementDone.Add(probeTimeout)) {
		t.Errorf("the schema chains read was left %v of its %v budget after the placement read; "+
			"its budget must start when it starts", chainsDeadline.Sub(placementDone), probeTimeout)
	}
	if evts.deadline.Before(chainsDone.Add(probeTimeout)) {
		t.Errorf("the event head read was left %v of its %v budget after the schema chains read; "+
			"its budget must start when it starts", evts.deadline.Sub(chainsDone), probeTimeout)
	}
}
