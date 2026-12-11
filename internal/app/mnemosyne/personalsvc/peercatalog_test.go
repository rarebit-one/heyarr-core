package personalsvc

import (
	"log/slog"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/controller/service"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// Mnemosyne serves neither media catalogue route on the peer surface (#975):
// a pushed catalog op would delete works from its database, and the snapshot's
// body is the media catalogue. Both routes answer 503. The deps are real, so
// nil here is the service's answer, not a missing database.
func TestPeerCatalogRoutesAreNil(t *testing.T) {
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: testdb.MigratedPath(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	ledger, err := corestore.OpenSharedChainLedger(db, eventLog, "peer-a", "site-a", log)
	if err != nil {
		t.Fatal(err)
	}
	d := service.PeerDeps{Log: log, DB: db, Events: eventLog, Ledger: ledger, SelfPeerID: "self"}

	if src := New().PeerCatalogOps(d); src != nil {
		t.Errorf("Mnemosyne converges catalog ops with %T; a pushed op would mutate its database", src)
	}
	if src := New().PeerCatalogSnapshots(d); src != nil {
		t.Errorf("Mnemosyne serves catalog snapshots with %T; it holds no media catalogue", src)
	}
}
