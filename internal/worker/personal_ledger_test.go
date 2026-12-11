package worker

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/config"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The personal worker's ledger (#959): built with NoMedia, because Mnemosyne's
// database is on its own fabric and personal chains (#975), and with the local
// store and placement siblings peer convergence plans with.

// 🔴 The options are exactly that: NoMedia, the content store, and this
// node's configured placement siblings.
func TestThePersonalWorkerOpensTheLedgerWithNoMedia(t *testing.T) {
	t.Parallel()
	var cfg config.Config
	cfg.Peer.Name, cfg.Peer.Site = "personal-a", "site-a"
	cfg.Placement.Siblings = []string{"sibling-1", "sibling-2"}
	store, err := cas.OpenFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	o := personalLedgerOptions(cfg, nil, nil, store, nil)
	if _, ok := o.Media.(corestore.NoMedia); !ok {
		t.Errorf("Media = %T, want corestore.NoMedia (Mnemosyne's own chains build no media tables)", o.Media)
	}
	if o.LocalStore != corestore.LocalHolder(store) {
		t.Errorf("LocalStore = %v, want the worker's content store", o.LocalStore)
	}
	if !reflect.DeepEqual(o.PlacementSiblings, cfg.Placement.Siblings) {
		t.Errorf("PlacementSiblings = %v, want %v", o.PlacementSiblings, cfg.Placement.Siblings)
	}
	if o.Name != "personal-a" || o.Site != "site-a" {
		t.Errorf("Name/Site = %q/%q, want personal-a/site-a", o.Name, o.Site)
	}
}

// 🔴 A personal database that still holds a legacy media row is refused by the
// personal worker's NoMedia ledger, rather than opened and left to release a
// blob that row reaches (#975: adoption leaves media tables in place, and
// both live databases were found to hold none). The same database with no
// media row opens, and an unpinned vault blob is released and reclaimed.
func TestThePersonalWorkersLedgerRefusesLegacyMediaRows(t *testing.T) {
	t.Parallel()
	for _, withAsset := range []bool{true, false} {
		name := map[bool]string{true: "with a legacy asset", false: "with none"}[withAsset]
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := testdb.Migrated(t)
			clock := newTestClock()
			eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			store, err := cas.OpenFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d, err := store.Put(ctx, strings.NewReader("legacy vault bytes"))
			if err != nil {
				t.Fatal(err)
			}
			blob := d.Hash.String()
			exec := func(q string, args ...any) {
				t.Helper()
				if _, err := db.Writer().ExecContext(ctx, q, args...); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			// The legacy rows are in the database before the ledger opens, so
			// opening it really meets them.
			const ts = "2026-08-01T00:00:00Z"
			exec(`INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, ?, ?)`, blob, d.Size, ts)
			if withAsset {
				exec(`INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-a', 'Films', 'movie', ?)`, ts)
				exec(`INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
					VALUES ('work-a', 'movie', 'movie:a', 'A', 'a', ?, ?)`, ts, ts)
				exec(`INSERT INTO editions (id, work_id, edition_key, created_at) VALUES ('edition-a', 'work-a', '', ?)`, ts)
				exec(`INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
						role, filename, identification_source, created_at, updated_at)
					VALUES ('asset-a', 'edition-a', 'lib-a', 'managed', ?, '/srv/media/a.mkv', 'primary', 'a.mkv', 'seeded', ?, ?)`,
					blob, ts, ts)
			}

			var cfg config.Config
			cfg.Peer.Name, cfg.Peer.Site = "personal-a", "site-a"
			o := personalLedgerOptions(cfg, db, eventLog, store, nil)
			o.Clock = clock
			ledger, err := corestore.OpenLedger(o)
			if withAsset {
				if !errors.Is(err, corestore.ErrMediaRowsPresent) {
					t.Fatalf("opening the personal ledger over a legacy asset = %v, want ErrMediaRowsPresent", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("opening the personal ledger: %v", err)
			}
			self, err := ledger.SelfPeer(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A legacy pin, removed: the release decision runs in the ledger.
			exec(`INSERT INTO placement_pins (blob_hash, peer_id, created_at) VALUES (?, ?, ?)`, blob, self, ts)
			mustNoErr(t, db.InTx(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `DELETE FROM placement_pins WHERE blob_hash = ?`, blob); err != nil {
					return err
				}
				_, err := ledger.UnpinTx(ctx, tx, blob, ts)
				return err
			}))
			var releases int
			mustNoErr(t, db.Reader().QueryRowContext(ctx, `SELECT count(*) FROM blob_releases WHERE blob_hash = ?`, blob).Scan(&releases))
			if releases != 1 {
				t.Fatalf("%d releases of an unreferenced vault blob, want 1", releases)
			}

			collector, err := integrity.NewCollector(integrity.Options{
				Store: store, Catalog: ledger, Clock: clock, HonourReleases: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if _, err := collector.Collect(ctx, integrity.CollectOptions{Apply: true, Grace: time.Hour}); err != nil {
					t.Fatal(err)
				}
				clock.advance(2 * time.Hour)
			}
			known, err := ledger.Known(ctx, []hashing.Hash{d.Hash})
			if err != nil {
				t.Fatal(err)
			}
			if known[blob] {
				t.Fatal("after two GC sweeps, the unreferenced vault blob's row still exists")
			}
		})
	}
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
