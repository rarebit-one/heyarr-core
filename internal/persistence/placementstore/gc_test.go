package placementstore_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// GC on a bare ledger (#975): the fabric's collector and checker run on a
// *corestore.Store built with NoMedia and a SelfPeerSource, with no media
// catalog anywhere, on a personal database with no media rows: one with no
// media tables, and one with the shared chain's media tables empty.

// stepClock is a clock a test moves forward.
type stepClock struct{ t time.Time }

func (c *stepClock) Now() time.Time { return c.t }

// 🔴 A vault blob released on a bare ledger is reclaimed by GC after the
// grace window, a pinned one is kept, and the checker marks a pinned blob
// whose bytes went missing, all with NoMedia answering for the media side.
func TestGCRunsOnABareNoMediaLedger(t *testing.T) {
	t.Parallel()
	for name, open := range map[string]func(*testing.T) *sqlite.DB{
		"no media tables":           noMediaDB,
		"empty legacy media tables": func(t *testing.T) *sqlite.DB { return testdb.Migrated(t) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			db := open(t)
			clock := &stepClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
			eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			self, err := corestore.NewSelfPeerSource(corestore.SelfPeerOptions{
				DB: db, Events: eventLog, Name: "personal-a", Site: "site-a", Clock: clock,
			})
			if err != nil {
				t.Fatal(err)
			}
			ledger, err := corestore.New(corestore.Options{
				DB: db, Events: eventLog, Clock: clock, SelfPeer: self.SelfPeer, Media: corestore.NoMedia{},
			})
			if err != nil {
				t.Fatal(err)
			}
			pins, err := placementstore.New(placementstore.Options{DB: db, Events: eventLog, Ledger: ledger, Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			store, err := cas.OpenFS(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			peer, err := ledger.SelfPeer(ctx)
			if err != nil {
				t.Fatal(err)
			}
			put := func(contents string) string {
				t.Helper()
				d, err := store.Put(ctx, bytes.NewReader([]byte(contents)))
				if err != nil {
					t.Fatal(err)
				}
				mustDo(t, pins.RecordVaultBlob(ctx, d.Hash.String(), d.Size, peer, nil))
				return d.Hash.String()
			}
			released, kept, lost := put("released vault bytes"), put("kept vault bytes"), put("lost vault bytes")
			mustDo(t, pins.UnpinPlacement(ctx, released, peer))

			collector, err := integrity.NewCollector(integrity.Options{
				Store: store, Catalog: ledger, Clock: clock, HonourReleases: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			sweep := func() integrity.Collection {
				t.Helper()
				out, err := collector.Collect(ctx, integrity.CollectOptions{Apply: true, Grace: time.Hour})
				if err != nil {
					t.Fatalf("collect: %v", err)
				}
				return out
			}
			if out := sweep(); len(out.Marked) != 1 || out.Marked[0].Hash != released || len(out.Reclaimed) != 0 {
				t.Fatalf("first sweep: marked %+v, reclaimed %+v; want only the released blob marked", out.Marked, out.Reclaimed)
			}
			clock.t = clock.t.Add(2 * time.Hour)
			if out := sweep(); len(out.Reclaimed) != 1 || out.Reclaimed[0].Hash != released {
				t.Fatalf("second sweep reclaimed %+v, want the released blob", out.Reclaimed)
			}
			known, err := ledger.Known(ctx, []hashing.Hash{hashing.MustParse(released), hashing.MustParse(kept)})
			if err != nil {
				t.Fatal(err)
			}
			if known[released] || !known[kept] {
				t.Fatalf("known after GC = %v, want the released blob gone and the pinned one kept", known)
			}
			if n := countRows(t, db, `SELECT count(*) FROM events WHERE type = ?`, string(events.TypeBlobReclaimed)); n != 1 {
				t.Fatalf("%d blob.reclaimed events, want 1", n)
			}

			mustDo(t, store.Delete(ctx, hashing.MustParse(lost)))
			checker, err := integrity.NewChecker(integrity.Options{Store: store, Catalog: ledger, Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := checker.Check(ctx, integrity.CheckOptions{}); err != nil {
				t.Fatalf("check: %v", err)
			}
			var state string
			if err := db.Reader().QueryRow(`SELECT state FROM replicas WHERE blob_hash = ? AND peer_id = ?`, lost, peer).
				Scan(&state); err != nil || state != "missing" {
				t.Fatalf("the lost blob's replica = %q, %v; want missing", state, err)
			}
		})
	}
}

func countRows(t *testing.T, db *sqlite.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Reader().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
