package mediasvc

import (
	"crypto/ed25519"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/catalogop"
	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// heyarr's peer surface answers a sibling's fan-out ask from its own catalog
// (ADR-0119 #924 amendment), now through the service seam rather than the
// profile-neutral core (#959): the asker's own acquire ops come back with their
// outcome and this node's site, and nobody else's do.
func TestPeerFanOutAnswersTheSignersOwnOps(t *testing.T) {
	ctx := t.Context()
	cfg := testConfig(t)
	cfg.Peer.Site = "south"
	testdb.WriteMigrated(t, cfg.Database.Path)
	db, err := sqlite.Open(ctx, sqlite.Options{Path: cfg.Database.Path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{DB: db, Events: eventLog, PeerName: "peer-b", PeerSite: "south"})
	if err != nil {
		t.Fatal(err)
	}

	// A sibling signs an acquire op; this node logged it and recorded that it
	// could not resolve the scope.
	at := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	_, sibling, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := catalogop.SignAcquire(sibling, "movie", "movie:arrival:2016", catalogop.Acquire{
		Scope: catalogop.ScopeWork, Aspect: catalogop.AspectPrimary, Profile: "living-room",
		Infohash: "0123456789abcdef0123456789abcdef01234567", Title: "Arrival 2016 2160p",
		WorkTitle: "Arrival", Year: 2016, Size: 1, SelectedAt: at, Site: "north",
	}, nil, at)
	if err != nil {
		t.Fatal(err)
	}
	op, err := catalogop.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	stamp := at.Format(time.RFC3339)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO catalog_ops (op_hash, content_type, work_key, op, signer, prev, iat, token, received_at)
			VALUES (?, 'movie', 'movie:arrival:2016', 'acquire', ?, '[]', ?, ?, ?)`,
			[]any{op.Hash, op.By, stamp, tok, stamp},
		},
		{`INSERT INTO catalog_op_applications (op_hash, outcome, detail, applied_at)
			VALUES (?, 'scope_unresolved', 'no such season', ?)`, []any{op.Hash, stamp}},
	} {
		if _, err := db.Writer().ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seeding: %v", err)
		}
	}

	src := New().PeerFanOut(service.PeerDeps{Config: cfg, DB: db, Events: eventLog, Ledger: cat.Store})
	if src == nil {
		t.Fatal("heyarr's service answers no fan-out; the peer route would 503")
	}

	got, err := src.FanOutFrom(ctx, op.By, "", 10)
	if err != nil {
		t.Fatalf("FanOutFrom: %v", err)
	}
	if got.Site != "south" {
		t.Errorf("answer site = %q, want this node's, south", got.Site)
	}
	if len(got.Applications) != 1 {
		t.Fatalf("%d applications, want 1: %+v", len(got.Applications), got.Applications)
	}
	a := got.Applications[0]
	if a.OpHash != op.Hash || a.Outcome != "scope_unresolved" || a.Detail != "no such season" || a.AppliedAt != stamp {
		t.Errorf("application = %+v, want op %s scope_unresolved at %s", a, op.Hash, stamp)
	}
	if a.State != "" {
		t.Errorf("state = %q for an op that reached no want, want empty", a.State)
	}

	other, err := src.FanOutFrom(ctx, "not-the-signer", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if other.Applications == nil || len(other.Applications) != 0 {
		t.Errorf("another signer sees %+v, want an empty, non-nil list", other.Applications)
	}
}
