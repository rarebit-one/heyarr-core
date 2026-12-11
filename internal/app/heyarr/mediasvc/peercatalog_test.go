package mediasvc

import (
	"log/slog"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// heyarr serves both media catalogue routes on the peer surface (#975), as the
// core did before they moved behind the service: the catalog op log over the
// controller database, and the snapshot over the peer surface's ledger, bound
// to this node's own peer id.
func TestPeerCatalogRoutesServeTheMediaCatalog(t *testing.T) {
	ctx := t.Context()
	db, err := sqlite.Open(ctx, sqlite.Options{Path: testdb.MigratedPath(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	cat, err := catalog.New(catalog.Options{DB: db, Events: eventLog, PeerName: "peer-a", PeerSite: "site-a", Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	d := service.PeerDeps{Log: log, DB: db, Events: eventLog, Ledger: cat.Store, SelfPeerID: "self-peer"}

	ops := New().PeerCatalogOps(d)
	if ops == nil {
		t.Fatal("heyarr answers no catalog ops; the two sites would never converge")
	}
	got, err := ops.Ops(ctx)
	if err != nil || len(got) != 0 {
		t.Errorf("a fresh catalog op log = %v, %v; want empty", got, err)
	}

	snaps := New().PeerCatalogSnapshots(d)
	src, ok := snaps.(snapshotSource)
	if !ok {
		t.Fatalf("heyarr's snapshot source is %T", snaps)
	}
	if src.ledger != cat.Store || src.self != "self-peer" {
		t.Errorf("the snapshot source is not bound to the peer surface's ledger and this node's id: %+v", src)
	}

	// No database or ledger (a peer surface that could not open one): both
	// routes answer 503 rather than panic on first use.
	if New().PeerCatalogOps(service.PeerDeps{}) != nil || New().PeerCatalogSnapshots(service.PeerDeps{}) != nil {
		t.Error("a service with no database still offered a catalogue route")
	}
}
