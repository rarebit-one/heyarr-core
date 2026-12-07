package placementstore_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/peer/placementwire"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The store on the shared ledger alone (#958): release intent is decided in
// corestore, in this store's transaction, and the media side of it is the
// Media the ledger was built with. corestore.MediaTables (the media catalog's) checks
// its assets, scanned library files and ready thumbnails; a personal database
// with no media rows says so by passing corestore.NoMedia. These build the
// store on a bare *corestore.Store, without the media catalog in between.

// selfPeer is the self peer a bare-ledger harness seeds.
const selfPeer = "01990000-0000-7000-8000-00000000self"

// errRefs is a media-reference check that cannot answer.
var errRefs = errors.New("injected media-reference failure")

// failingMedia is a Media whose every question fails with errRefs, counting
// the transaction checks it was asked.
type failingMedia struct{ asked *int }

func (f failingMedia) ReferencedTx(context.Context, *sql.Tx, string) (bool, error) {
	*f.asked++
	return false, errRefs
}
func (failingMedia) ReferencedSQL(string) string     { return "0" }
func (failingMedia) ReferenceCountSQL(string) string { return "0" }
func (failingMedia) DesiredBlobsQuery() string       { return `SELECT '' WHERE 0` }
func (failingMedia) DesiredSQL(string) string        { return "0" }
func (failingMedia) ReclaimedTx(context.Context, *sql.Tx, *events.Log, string) ([]events.Event, error) {
	return nil, errRefs
}

func (failingMedia) MissingTx(context.Context, *sql.Tx, *events.Log, string, string, string) ([]events.Event, error) {
	return nil, errRefs
}

// newLedgerHarness builds the store over a bare ledger on db, with media as
// its Media. Both peers are seeded. h.cat is nil: the media
// catalog is not built, so nothing here can reach it by accident.
func newLedgerHarness(t *testing.T, db *sqlite.DB, media corestore.Media) *harness {
	t.Helper()
	clock := fixedClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := corestore.New(corestore.Options{
		DB: db, Events: eventLog, Clock: clock, Media: media,
		SelfPeer: func(context.Context) (string, error) { return selfPeer, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := placementstore.New(placementstore.Options{DB: db, Events: eventLog, Ledger: ledger, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{db: db, events: eventLog, store: store, ledgerStore: ledger}
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES (?, 'self-peer', 'site-a', 'full', 1, ?, ?)`, selfPeer, stamp, stamp)
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES (?, 'remote-peer', 'site-b', 'full', 0, ?, ?)`, remotePeer, stamp, stamp)
	return h
}

// noMediaDB is a migrated database without the media tables a personal
// database on its own chain will not have (#975): no assets, scanned_files or
// derived_thumbnails. NoMedia passes it (absent tables hold no media rows).
func noMediaDB(t *testing.T) *sqlite.DB {
	t.Helper()
	db := testdb.Migrated(t)
	for _, table := range []string{"assets", "scanned_files", "derived_thumbnails"} {
		if _, err := db.Writer().Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("dropping %s: %v", table, err)
		}
	}
	var left int
	if err := db.Reader().QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('assets', 'scanned_files', 'derived_thumbnails')`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("%d media tables still in the no-media database", left)
	}
	return db
}

// ledger is the bare ledger a newLedgerHarness built the store over.
func (h *harness) ledger(t *testing.T) *corestore.Store {
	t.Helper()
	if h.ledgerStore == nil {
		t.Fatal("not a bare-ledger harness")
	}
	return h.ledgerStore
}

// released is the cause of blob's release row, or "" when there is none.
func (h *harness) released(t *testing.T, blob string) string {
	t.Helper()
	var cause string
	err := h.db.Reader().QueryRow(`SELECT cause FROM blob_releases WHERE blob_hash = ?`, blob).Scan(&cause)
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return cause
}

// take and withdraw are a sibling (remotePeer) placing blob here and then
// withdrawing everything it placed.
func (h *harness) take(t *testing.T, blob string) {
	t.Helper()
	entries := []placementwire.Entry{{BlobHash: blob, Size: 1024, Held: true}}
	if _, _, err := h.store.ReplacePlacements(context.Background(), remotePeer, all, entries); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) withdraw(t *testing.T) error {
	t.Helper()
	_, _, err := h.store.ReplacePlacements(context.Background(), remotePeer, all, nil)
	return err
}

// seedAsset makes blob a catalogued asset's bytes.
func (h *harness) seedAsset(t *testing.T, blob string) {
	t.Helper()
	h.exec(t, `INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-a', 'Films', 'movie', ?)`, stamp)
	h.exec(t, `INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
		VALUES ('work-a', 'movie', 'movie:seeded:a', 'Seeded', 'seeded', ?, ?)`, stamp, stamp)
	h.exec(t, `INSERT INTO editions (id, work_id, edition_key, created_at) VALUES ('edition-a', 'work-a', '', ?)`, stamp)
	h.exec(t, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
			role, filename, identification_source, created_at, updated_at)
		VALUES ('asset-a', 'edition-a', 'lib-a', 'managed', ?, '/srv/films/seeded.mkv', 'primary', 'seeded.mkv', 'seeded', ?, ?)`,
		blob, stamp, stamp)
}

// seedScannedFile makes blob a scanned library file's bytes.
func (h *harness) seedScannedFile(t *testing.T, blob string) {
	t.Helper()
	h.exec(t, `INSERT INTO libraries (id, name, content_type, enabled, created_at)
		VALUES ('lib-s', 'Shows', 'movie', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
		VALUES ('root-s', 'lib-s', '/srv/shows', 'link', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO scanned_files (root_id, path, size, mtime_ns, blob_hash, scanned_at)
		VALUES ('root-s', 'show.mkv', 1024, 1, ?, ?)`, blob, stamp)
}

// 🔴 A media reference, an asset or a scanned library file, each on its own,
// keeps a blob from being released when its last pin or taken placement goes,
// whether the store reaches the ledger through the media catalog or as a bare
// ledger handed the catalog's check. The same blob with no media reference is
// released, so the check is what made the difference.
func TestAMediaReferencePreventsRelease(t *testing.T) {
	t.Parallel()
	wirings := map[string]func(t *testing.T) *harness{
		"through the catalog": func(t *testing.T) *harness {
			h := newHarness(t)
			h.seedRemotePeer(t)
			return h
		},
		"bare ledger": func(t *testing.T) *harness {
			return newLedgerHarness(t, testdb.Migrated(t), corestore.MediaTables{})
		},
	}
	refs := map[string]func(h *harness, t *testing.T, blob string){
		"none":         func(*harness, *testing.T, string) {},
		"asset":        (*harness).seedAsset,
		"scanned file": (*harness).seedScannedFile,
	}
	removals := map[string]struct {
		want   string
		add    func(h *harness, t *testing.T, blob string)
		remove func(h *harness, t *testing.T, blob string)
	}{
		"unpin": {
			want: "unpinned",
			add: func(h *harness, t *testing.T, blob string) {
				mustDo(t, h.store.PinPlacement(context.Background(), blob, remotePeer))
			},
			remove: func(h *harness, t *testing.T, blob string) {
				mustDo(t, h.store.UnpinPlacement(context.Background(), blob, remotePeer))
			},
		},
		"withdraw": {
			want:   "withdrawn",
			add:    (*harness).take,
			remove: func(h *harness, t *testing.T, _ string) { mustDo(t, h.withdraw(t)) },
		},
	}
	for wiring, build := range wirings {
		for ref, seed := range refs {
			for removal, r := range removals {
				t.Run(wiring+"/"+ref+"/"+removal, func(t *testing.T) {
					t.Parallel()
					h := build(t)
					blob := hashOf('a')
					h.seedBlobs(t, blob)
					seed(h, t, blob)
					r.add(h, t, blob)
					r.remove(h, t, blob)

					want, wantEvents := r.want, 1
					if ref != "none" {
						want, wantEvents = "", 0
					}
					if got := h.released(t, blob); got != want {
						t.Errorf("release cause = %q, want %q", got, want)
					}
					if got := h.eventsOfType(t, events.TypeBlobReleased); got != wantEvents {
						t.Errorf("%d blob.released events, want %d", got, wantEvents)
					}
				})
			}
		}
	}
}

// 🔴 A personal database with no media tables runs the whole pin and
// placement life on a ledger built with NoMedia: pin, unpin and
// release; pin again and clear it; take, withdraw and release. Handed the
// media catalog's check instead, the same database fails closed: the check
// cannot read tables that are not there, and the unpin leaves nothing behind.
func TestAPersonalSchemaWithoutMediaTablesWorks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("NoMedia", func(t *testing.T) {
		t.Parallel()
		h := newLedgerHarness(t, noMediaDB(t), corestore.NoMedia{})
		pinned, taken := hashOf('a'), hashOf('b')
		h.seedBlobs(t, pinned)

		mustDo(t, h.store.PinPlacement(ctx, pinned, selfPeer))
		mustDo(t, h.store.UnpinPlacement(ctx, pinned, selfPeer))
		if got := h.released(t, pinned); got != "unpinned" {
			t.Fatalf("unpinning the only pin: release cause = %q, want unpinned", got)
		}
		mustDo(t, h.store.PinPlacement(ctx, pinned, selfPeer))
		if got := h.released(t, pinned); got != "" {
			t.Fatalf("pinned again, the %q release still stands", got)
		}

		h.take(t, taken)
		if got := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ?`, taken); got != 1 {
			t.Fatalf("the taken placement adopted %d blobs rows, want 1", got)
		}
		mustDo(t, h.withdraw(t))
		if got := h.released(t, taken); got != "withdrawn" {
			t.Fatalf("withdrawing the only placement: release cause = %q, want withdrawn", got)
		}
		if got := h.eventsOfType(t, events.TypeBlobReleased); got != 2 {
			t.Errorf("%d blob.released events, want 2", got)
		}
		if got := h.eventsOfType(t, events.TypeBlobReleaseCleared); got != 1 {
			t.Errorf("%d blob.release_cleared events, want 1", got)
		}
	})

	t.Run("the media catalog's check fails closed", func(t *testing.T) {
		t.Parallel()
		h := newLedgerHarness(t, noMediaDB(t), corestore.MediaTables{})
		blob := hashOf('a')
		h.seedBlobs(t, blob)
		mustDo(t, h.store.PinPlacement(ctx, blob, selfPeer))
		before := h.dump(t)
		if err := h.store.UnpinPlacement(ctx, blob, selfPeer); err == nil {
			t.Fatal("an unpin whose media check cannot read its tables succeeded")
		}
		if after := h.dump(t); after != before {
			t.Fatalf("the refused unpin changed the database:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	})
}

// 🔴 A media-reference check that errors fails the write that asked it, and
// the whole transaction rolls back: the pin or taken placement stays, and
// there is no release row, no grace-window change and no event. An
// unreadable reference is not evidence that there is none.
func TestAMediaReferenceErrorRollsTheWriteBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	day := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	cases := map[string]struct {
		setup func(t *testing.T, h *harness, blob string)
		write func(t *testing.T, h *harness) error
	}{
		"unpin": {
			setup: func(t *testing.T, h *harness, blob string) {
				mustDo(t, h.store.PinPlacement(ctx, blob, selfPeer))
			},
			write: func(_ *testing.T, h *harness) error {
				return h.store.UnpinPlacement(ctx, hashOf('a'), selfPeer)
			},
		},
		"withdraw": {
			setup: func(t *testing.T, h *harness, blob string) { h.take(t, blob) },
			write: func(t *testing.T, h *harness) error { return h.withdraw(t) },
		},
		"expire": {
			setup: func(t *testing.T, h *harness, blob string) { h.uploadPin(t, blob, selfPeer, "exec-a", day) },
			write: func(_ *testing.T, h *harness) error {
				_, err := h.store.ExpireProvisionalPins(ctx, day.Add(time.Minute))
				return err
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			asked := 0
			failing := failingMedia{asked: &asked}
			h := newLedgerHarness(t, testdb.Migrated(t), failing)
			blob := hashOf('a')
			h.seedBlobs(t, blob)
			// A sweep's grace-window mark, which a recorded release would reset.
			h.exec(t, `UPDATE blobs SET unreferenced_since = ? WHERE hash = ?`, stamp, blob)
			tc.setup(t, h, blob)

			before := h.dump(t)
			err := tc.write(t, h)
			if !errors.Is(err, errRefs) {
				t.Fatalf("%s with a failing media check: err = %v, want it to wrap the check's error", name, err)
			}
			if asked == 0 {
				t.Fatal("the media check was never asked; nothing above proves anything")
			}
			if after := h.dump(t); after != before {
				t.Fatalf("a %s whose media check failed changed the database:\nbefore:\n%s\nafter:\n%s", name, before, after)
			}
			if got := h.eventsOfType(t, events.TypeBlobReleased); got != 0 {
				t.Errorf("%d blob.released events, want 0", got)
			}
		})
	}
}

// 🔴 Pinned again inside the grace window, through a bare ledger: the pin
// clears the release and the mark in its own transaction, and the media
// catalog's reclaim, which decided on the old release, then refuses with
// ErrWantedAgain and keeps the blob (#779).
func TestPinningAgainInTheGraceWindowThroughTheLedgerStopsTheReclaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := testdb.Migrated(t)
	h := newLedgerHarness(t, db, corestore.MediaTables{})
	// GC is still the media catalog's (#958 slice 4), on the same database and
	// event log.
	cat, err := catalog.New(catalog.Options{DB: db, Events: h.events, PeerName: "test", PeerSite: "test-site"})
	if err != nil {
		t.Fatal(err)
	}
	blob := hashOf('9')
	h.seedBlobs(t, blob)
	parsed, err := hashing.Parse(blob)
	if err != nil {
		t.Fatal(err)
	}

	mustDo(t, h.store.PinPlacement(ctx, blob, selfPeer))
	mustDo(t, h.store.UnpinPlacement(ctx, blob, selfPeer))
	mustDo(t, cat.MarkUnreferenced(ctx, []hashing.Hash{parsed}, time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)))
	b, err := cat.Blob(ctx, parsed)
	if err != nil {
		t.Fatal(err)
	}
	if b.ReleasedAt.IsZero() || b.UnreferencedSince.IsZero() {
		t.Fatalf("setup: want a released, marked blob, got %+v", b)
	}
	at := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	mustDo(t, cat.RecordDurability(ctx, integrity.Evidence{
		BlobHash: b.Hash, Size: 1024, Basis: integrity.BasisReleased, RecordedAt: at,
		ReleasedAt: b.ReleasedAt, UnreferencedSince: b.UnreferencedSince,
	}))

	// The owner pins it again before the delete.
	mustDo(t, h.store.PinPlacement(ctx, blob, selfPeer))
	if got := h.released(t, blob); got != "" {
		t.Fatalf("pinned again, the %q release still stands", got)
	}
	if n := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ? AND unreferenced_since IS NOT NULL`, blob); n != 0 {
		t.Error("pinned again, the grace-window mark still stands")
	}
	cleared := h.eventPayloads(t, events.TypeBlobReleaseCleared)
	if len(cleared) != 1 || cleared[0]["why"] != "pinned" {
		t.Fatalf("release_cleared events = %v, want one with why=pinned", cleared)
	}

	if err := cat.Reclaim(ctx, parsed, 1024, true, at); !errors.Is(err, integrity.ErrWantedAgain) {
		t.Fatalf("Reclaim = %v, want ErrWantedAgain", err)
	}
	if n := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ?`, blob); n != 1 {
		t.Fatal("the re-pinned blob's row was deleted")
	}
}

// 🔴 The restricted-read check on a bare ledger (#958): a pinned or taken blob
// is vault ciphertext when the ledger's media check finds nothing, on a
// personal database with no media tables too. A check that errors is an
// error, never a yes; a blob nothing pins or takes is not vault and does not
// ask it.
func TestIsVaultBlobOnTheLedger(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pinned, taken, neither := hashOf('a'), hashOf('b'), hashOf('c')

	t.Run("NoMedia", func(t *testing.T) {
		t.Parallel()
		h := newLedgerHarness(t, noMediaDB(t), corestore.NoMedia{})
		ledger := h.ledger(t)
		h.seedBlobs(t, pinned)
		mustDo(t, h.store.PinPlacement(ctx, pinned, selfPeer))
		h.take(t, taken)
		for blob, want := range map[string]bool{pinned: true, taken: true, neither: false} {
			if got, err := ledger.IsVaultBlob(ctx, blob); err != nil || got != want {
				t.Errorf("IsVaultBlob(%s) = %v, %v; want %v", blob[:9], got, err, want)
			}
		}
	})

	t.Run("a failing check", func(t *testing.T) {
		t.Parallel()
		h := newLedgerHarness(t, testdb.Migrated(t), failingMedia{asked: new(int)})
		ledger := h.ledger(t)
		h.seedBlobs(t, pinned)
		mustDo(t, h.store.PinPlacement(ctx, pinned, selfPeer))
		if got, err := ledger.IsVaultBlob(ctx, pinned); !errors.Is(err, errRefs) || got {
			t.Errorf("IsVaultBlob(pinned) = %v, %v; want false and the check's error", got, err)
		}
		if got, err := ledger.IsVaultBlob(ctx, neither); err != nil || got {
			t.Errorf("IsVaultBlob(unpinned) = %v, %v; want false, nil", got, err)
		}
	})
}

// 🔴 The first upload on a fresh bare-ledger database (#975): no catalog, no
// self row seeded. The personal service resolves its self peer id from the
// ledger when it starts (personalsvc hands the upload route SelfPeerID), and
// the ledger's SelfPeerSource creates the row on that first use, once; the
// upload then records its replica against a known peer rather than failing
// on an unknown one.
func TestABareLedgerCreatesItsSelfRowForTheFirstUpload(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := noMediaDB(t)
	clock := fixedClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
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
	store, err := placementstore.New(placementstore.Options{DB: db, Events: eventLog, Ledger: ledger, Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{db: db, events: eventLog, store: store, ledgerStore: ledger}

	if n := h.count(t, `SELECT count(*) FROM peers WHERE is_self = 1`); n != 0 {
		t.Fatalf("setup: %d self rows before first use, want 0", n)
	}
	peer, err := ledger.SelfPeer(ctx) // what the service does at startup
	if err != nil {
		t.Fatalf("SelfPeer on a fresh bare ledger: %v", err)
	}
	blob := hashOf('a')
	if err := store.RecordVaultUpload(ctx, blob, 64, peer,
		placementstore.UploadPin{Uploader: "exec-a", ProvisionalUntil: clock.t.Add(24 * time.Hour)}, nil); err != nil {
		t.Fatalf("the first upload: %v", err)
	}
	if n := h.count(t, `SELECT count(*) FROM replicas WHERE blob_hash = ? AND peer_id = ? AND state = 'present'`, blob, peer); n != 1 {
		t.Fatalf("%d present replicas on the self peer, want 1", n)
	}
	if n := h.count(t, `SELECT count(*) FROM peers WHERE is_self = 1`); n != 1 {
		t.Fatalf("%d self rows, want 1", n)
	}
	if got := h.eventsOfType(t, events.TypePeerRegistered); got != 1 {
		t.Fatalf("%d peer.registered events, want 1", got)
	}
	if again, err := ledger.SelfPeer(ctx); err != nil || again != peer {
		t.Fatalf("SelfPeer again = %q, %v; want %q", again, err, peer)
	}
}
