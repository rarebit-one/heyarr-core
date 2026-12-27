package corestore_test

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The guards a ledger built without the media catalog needs (#975): NoMedia
// must not answer "no media" on a database whose media tables hold media rows
// (empty legacy tables are no media, and pass), and the ledger must be able to
// create its own self peer row.

var mediaTables = []string{"assets", "derived_thumbnails", "music_album_candidates", "music_album_overrides", "scanned_files"}

const (
	stamp    = "2026-12-07T00:00:00Z"
	someBlob = "blake3:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

// openDB opens a fresh, fully migrated database (the shared chain's schema,
// media tables included, all empty) and drops the media tables in drop.
func openDB(t *testing.T, drop ...string) (*sqlite.DB, *events.Log) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "heyarr.db")
	testdb.WriteMigrated(t, path)
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, table := range drop {
		if _, err := db.Writer().Exec(`DROP TABLE ` + table); err != nil {
			t.Fatalf("dropping %s: %v", table, err)
		}
	}
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	return db, log
}

func exec(t *testing.T, db *sqlite.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Writer().Exec(query, args...); err != nil {
		t.Fatalf("seeding (%s): %v", query, err)
	}
}

// seedMediaRow writes one row to a media table: an asset, a scanned library
// file, or a derived thumbnail in status (ready or undecodable).
func seedMediaRow(t *testing.T, db *sqlite.DB, table, status string) {
	t.Helper()
	exec(t, db, `INSERT OR IGNORE INTO blobs (hash, size, first_seen_at) VALUES (?, 1024, ?)`, someBlob, stamp)
	switch table {
	case "assets":
		exec(t, db, `INSERT INTO libraries (id, name, content_type, created_at) VALUES ('lib-a', 'Films', 'movie', ?)`, stamp)
		exec(t, db, `INSERT INTO works (id, content_type, work_key, title, sort_title, created_at, updated_at)
			VALUES ('work-a', 'movie', 'movie:a', 'A', 'a', ?, ?)`, stamp, stamp)
		exec(t, db, `INSERT INTO editions (id, work_id, edition_key, created_at) VALUES ('edition-a', 'work-a', '', ?)`, stamp)
		exec(t, db, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash, source_path,
				role, filename, identification_source, created_at, updated_at)
			VALUES ('asset-a', 'edition-a', 'lib-a', 'managed', ?, '/srv/media/a.mkv', 'primary', 'a.mkv', 'seeded', ?, ?)`,
			someBlob, stamp, stamp)
	case "scanned_files":
		exec(t, db, `INSERT INTO libraries (id, name, content_type, enabled, created_at) VALUES ('lib-s', 'Shows', 'movie', 1, ?)`, stamp)
		exec(t, db, `INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
			VALUES ('root-s', 'lib-s', '/srv/media', 'link', 1, ?)`, stamp)
		exec(t, db, `INSERT INTO scanned_files (root_id, path, size, mtime_ns, blob_hash, scanned_at)
			VALUES ('root-s', 's.mkv', 1024, 1, ?, ?)`, someBlob, stamp)
	case "music_album_candidates", "music_album_overrides":
		exec(t, db, `INSERT INTO works(id,content_type,work_key,title,sort_title,created_at,updated_at)
			VALUES ('w','music','music-recording:r','A','a',?,?)`, stamp, stamp)
		if table == "music_album_candidates" {
			exec(t, db, `INSERT INTO music_album_candidates VALUES
				('w','digest',1,'key','asset','embedded','','',0,?,'','',0,0,0,'provisional',0,'tags')`, someBlob)
		} else {
			exec(t, db, `INSERT INTO music_album_overrides VALUES ('w','digest','asset','manual',1,0,NULL,NULL,?)`, someBlob)
		}
	case "derived_thumbnails":
		exec(t, db, `INSERT INTO derived_thumbnails (source_hash, bucket, recipe, status, thumb_hash, created_at)
			VALUES (?, 1, 1, ?, ?, ?)`, "blake3:"+strings.Repeat("0", 64), status, someBlob, stamp)
	default:
		t.Fatalf("no seed for %s", table)
	}
}

// answerNone is a Media answering nothing and changing nothing that is not
// NoMedia, so it makes no claim New checks.
type answerNone struct{}

func (answerNone) ReferencedTx(context.Context, *sql.Tx, string) (bool, error) { return false, nil }
func (answerNone) ReferencedSQL(string) string                                 { return "0" }
func (answerNone) ReferenceCountSQL(string) string                             { return "0" }
func (answerNone) DesiredBlobsQuery() string                                   { return `SELECT '' WHERE 0` }
func (answerNone) DesiredSQL(string) string                                    { return "0" }
func (answerNone) ReclaimedTx(context.Context, *sql.Tx, *events.Log, string) ([]events.Event, error) {
	return nil, nil
}

func (answerNone) MissingTx(context.Context, *sql.Tx, *events.Log, string, string, string) ([]events.Event, error) {
	return nil, nil
}

// delegating is a Media that forwards every call to NoMedia without embedding
// it, so New cannot recognise the claim.
type delegating struct{ inner corestore.NoMedia }

func (d delegating) ReferencedTx(ctx context.Context, tx *sql.Tx, h string) (bool, error) {
	return d.inner.ReferencedTx(ctx, tx, h)
}
func (d delegating) ReferencedSQL(b string) string     { return d.inner.ReferencedSQL(b) }
func (d delegating) ReferenceCountSQL(b string) string { return d.inner.ReferenceCountSQL(b) }
func (d delegating) DesiredBlobsQuery() string         { return d.inner.DesiredBlobsQuery() }
func (d delegating) DesiredSQL(b string) string        { return d.inner.DesiredSQL(b) }
func (d delegating) ReclaimedTx(ctx context.Context, tx *sql.Tx, log *events.Log, h string) ([]events.Event, error) {
	return d.inner.ReclaimedTx(ctx, tx, log, h)
}

func (d delegating) MissingTx(ctx context.Context, tx *sql.Tx, log *events.Log, h, p, s string) ([]events.Event, error) {
	return d.inner.MissingTx(ctx, tx, log, h, p, s)
}

// embedding is a Media that embeds NoMedia: it inherits the claim, and New
// checks it.
type embedding struct{ corestore.NoMedia }

func newLedger(db *sqlite.DB, log *events.Log, media corestore.Media) (*corestore.Store, error) {
	return corestore.New(corestore.Options{
		DB: db, Events: log, Media: media,
		SelfPeer: func(context.Context) (string, error) { return "self-peer", nil },
	})
}

// 🔴 New keys the guard on media ROWS (#975): NoMedia is built on a database
// whose media tables are absent, or present and empty (an adopted database's
// inert legacy tables), and refused, naming the table, when assets, scanned
// files or ready thumbnails hold a row. An undecodable thumbnail references
// nothing and does not refuse.
func TestNoMediaIsRefusedOnlyWhereMediaRowsExist(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		drop    []string
		seed    string // a media table to give a row, or ""
		status  string
		refused bool
	}{
		{name: "no media tables", drop: mediaTables},
		{name: "empty legacy media tables"},
		{name: "an asset", seed: "assets", refused: true},
		{name: "a scanned file", seed: "scanned_files", refused: true},
		{name: "a candidate cover", seed: "music_album_candidates", refused: true},
		{name: "an override cover", seed: "music_album_overrides", refused: true},
		{name: "a ready thumbnail", seed: "derived_thumbnails", status: "ready", refused: true},
		{name: "an undecodable thumbnail", seed: "derived_thumbnails", status: "undecodable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			db, log := openDB(t, tc.drop...)
			if tc.seed != "" {
				seedMediaRow(t, db, tc.seed, tc.status)
			}
			_, err := newLedger(db, log, corestore.NoMedia{})
			if !tc.refused {
				if err != nil {
					t.Fatalf("New = %v, want it built", err)
				}
				return
			}
			if !errors.Is(err, corestore.ErrMediaRowsPresent) || !strings.Contains(err.Error(), tc.seed) {
				t.Fatalf("New = %v, want ErrMediaRowsPresent naming %s", err, tc.seed)
			}
			if !errors.Is(err, corestore.ErrMediaTablesPresent) {
				t.Error("the refusal does not match ErrMediaTablesPresent, #985's name for it")
			}
			if _, err := newLedger(db, log, answerNone{}); err != nil {
				t.Fatalf("New with a Media that is not NoMedia = %v, want it built", err)
			}
		})
	}
}

// 🔴 The claim is found by type, not by luck: a Media that embeds NoMedia
// inherits it and is checked at New; one that delegates without embedding is
// not recognised there, and is refused at its first transaction instead.
func TestNoMediaIsRecognisedByType(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	seedMediaRow(t, db, "assets", "")
	if _, err := newLedger(db, log, embedding{}); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("New with a Media embedding NoMedia = %v, want ErrMediaRowsPresent", err)
	}
	store, err := newLedger(db, log, delegating{})
	if err != nil {
		t.Fatalf("New with a delegating Media = %v; it makes no claim New can see", err)
	}
	if err := ask(t, store, db); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("asked inside a transaction = %v, want ErrMediaRowsPresent", err)
	}
}

// ask runs the store's media check inside a read transaction.
func ask(t *testing.T, store *corestore.Store, db *sqlite.DB) error {
	t.Helper()
	tx, err := db.Reader().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	referenced, err := store.MediaReferencedTx(t.Context(), tx, someBlob)
	if err == nil && referenced {
		t.Fatal("NoMedia answered yes")
	}
	return err
}

// 🔴 Every NoMedia hook re-checks inside the transaction it runs in, against
// that transaction's snapshot: a media row written after the store was built
// refuses the release check, the reclaim hook and the missing hook alike.
func TestNoMediaRefusesInsideTheTransaction(t *testing.T) {
	t.Parallel()
	hooks := map[string]func(ctx context.Context, tx *sql.Tx, log *events.Log) error{
		"ReferencedTx": func(ctx context.Context, tx *sql.Tx, _ *events.Log) error {
			_, err := corestore.NoMedia{}.ReferencedTx(ctx, tx, someBlob)
			return err
		},
		"ReclaimedTx": func(ctx context.Context, tx *sql.Tx, log *events.Log) error {
			_, err := corestore.NoMedia{}.ReclaimedTx(ctx, tx, log, someBlob)
			return err
		},
		"MissingTx": func(ctx context.Context, tx *sql.Tx, log *events.Log) error {
			_, err := corestore.NoMedia{}.MissingTx(ctx, tx, log, someBlob, "self-peer", stamp)
			return err
		},
	}
	for name, hook := range hooks {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			db, log := openDB(t)
			if _, err := newLedger(db, log, corestore.NoMedia{}); err != nil {
				t.Fatal(err)
			}
			run := func() error {
				var err error
				_ = db.InTx(t.Context(), func(tx *sql.Tx) error {
					err = hook(t.Context(), tx, log)
					return err
				})
				return err
			}
			if err := run(); err != nil {
				t.Fatalf("%s with empty media tables = %v, want no error", name, err)
			}
			seedMediaRow(t, db, "scanned_files", "")
			if err := run(); !errors.Is(err, corestore.ErrMediaRowsPresent) {
				t.Fatalf("%s after a scanned file appeared = %v, want ErrMediaRowsPresent", name, err)
			}
		})
	}
}

// The check reads the transaction's own snapshot: a row the transaction
// itself wrote refuses inside it.
func TestNoMediaSeesItsOwnTransactionsRows(t *testing.T) {
	t.Parallel()
	db, _ := openDB(t, "assets", "scanned_files")
	err := db.InTx(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO derived_thumbnails (source_hash, bucket, recipe, status, thumb_hash, created_at)
			VALUES (?, 1, 1, 'ready', ?, ?)`, "blake3:"+strings.Repeat("0", 64), someBlob, stamp); err != nil {
			return err
		}
		_, err := corestore.NoMedia{}.ReferencedTx(t.Context(), tx, someBlob)
		return err
	})
	if !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("NoMedia in a transaction that wrote a ready thumbnail = %v, want ErrMediaRowsPresent", err)
	}
}

// newSource is a self peer source over db, as a ledger built without the
// catalog would be given.
func newSource(t *testing.T, db *sqlite.DB, log *events.Log) *corestore.SelfPeerSource {
	t.Helper()
	src, err := corestore.NewSelfPeerSource(corestore.SelfPeerOptions{
		DB: db, Events: log, Name: "peer-a", Site: "site-a",
		Clock: fixedClock{time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return src
}

func selfRows(t *testing.T, db *sqlite.DB) (rows, registered int) {
	t.Helper()
	if err := db.Reader().QueryRow(`SELECT count(*) FROM peers WHERE is_self = 1`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.Reader().QueryRow(`SELECT count(*) FROM events WHERE type = ?`,
		string(events.TypePeerRegistered)).Scan(&registered); err != nil {
		t.Fatal(err)
	}
	return rows, registered
}

// 🔴 A self peer source creates the self row on first use, on a fresh database
// with no catalog, exactly once, emits peer.registered once, and answers the
// same id after.
func TestASelfPeerSourceCreatesTheSelfRowOnce(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	src := newSource(t, db, log)
	first, err := src.SelfPeer(t.Context())
	if err != nil || first == "" {
		t.Fatalf("SelfPeer = %q, %v", first, err)
	}
	again, err := src.SelfPeer(t.Context())
	if err != nil || again != first {
		t.Fatalf("second SelfPeer = %q, %v; want %q", again, err, first)
	}
	if fresh, err := newSource(t, db, log).SelfPeer(t.Context()); err != nil || fresh != first {
		t.Fatalf("a second source = %q, %v; want the existing row %q", fresh, err, first)
	}
	if rows, registered := selfRows(t, db); rows != 1 || registered != 1 {
		t.Fatalf("%d self rows and %d peer.registered events, want 1 and 1", rows, registered)
	}
	var name, site, mode string
	if err := db.Reader().QueryRow(`SELECT name, site, mode FROM peers WHERE id = ?`, first).Scan(&name, &site, &mode); err != nil {
		t.Fatal(err)
	}
	if name != "peer-a" || site != "site-a" || mode != "full" {
		t.Errorf("self row = %s/%s/%s, want peer-a/site-a/full", name, site, mode)
	}
}

// 🔴 Concurrent first use is safe under the single writer: callers sharing a
// source, and separate sources over the same database (separate roles), all
// get one id, one row and one event. A loser of the insert race re-reads.
func TestConcurrentFirstUseCreatesOneSelfRow(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	shared := newSource(t, db, log)
	const callers = 16
	ids := make([]string, 2*callers)
	errs := make([]error, 2*callers)
	var wg sync.WaitGroup
	for i := range 2 * callers {
		src := shared
		if i >= callers {
			src = newSource(t, db, log) // its own source: another role
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids[i], errs[i] = src.SelfPeer(context.Background())
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil {
			t.Fatalf("caller %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("caller %d got %q, caller 0 got %q", i, ids[i], ids[0])
		}
	}
	if rows, registered := selfRows(t, db); rows != 1 || registered != 1 {
		t.Fatalf("%d self rows and %d peer.registered events, want 1 and 1", rows, registered)
	}
}

// A peer row with this node's name that is not marked self is a configuration
// mistake the source names rather than adopts, as the catalog always did.
func TestASelfPeerSourceRefusesANameTakenByAnotherPeer(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	if _, err := db.Writer().Exec(`INSERT INTO peers (id, name, site, mode, is_self, created_at)
		VALUES ('other', 'peer-a', 'site-b', 'full', 0, '2026-12-07T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if id, err := newSource(t, db, log).SelfPeer(t.Context()); err == nil || !strings.Contains(err.Error(), "peer.name must be unique") {
		t.Fatalf("SelfPeer = %q, %v; want the duplicate name named", id, err)
	}
}

// NewSelfPeerSource refuses what every call needs.
func TestNewSelfPeerSourceRefusesAMissingDependency(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	for name, o := range map[string]corestore.SelfPeerOptions{
		"no database":  {Events: log, Name: "peer-a"},
		"no event log": {DB: db, Name: "peer-a"},
		"no name":      {DB: db, Events: log},
	} {
		if _, err := corestore.NewSelfPeerSource(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// overriding embeds NoMedia (so it carries the claim) and overrides every
// transaction hook with a plain "none" that does not probe: only the Store's
// own enforcement can refuse it.
type overriding struct{ corestore.NoMedia }

func (overriding) ReferencedTx(context.Context, *sql.Tx, string) (bool, error) { return false, nil }
func (overriding) ReclaimedTx(context.Context, *sql.Tx, *events.Log, string) ([]events.Event, error) {
	return nil, nil
}

func (overriding) MissingTx(context.Context, *sql.Tx, *events.Log, string, string, string) ([]events.Event, error) {
	return nil, nil
}

// nilMedia is a pointer Media, for the typed-nil case.
type nilMedia struct{ answerNone }

// 🔴 New refuses a typed-nil Media (a nil pointer in a non-nil interface),
// which would pass a plain nil check and panic on first use.
func TestNewRefusesATypedNilMedia(t *testing.T) {
	t.Parallel()
	db, log := openDB(t)
	for name, media := range map[string]corestore.Media{
		"nil *NoMedia":     (*corestore.NoMedia)(nil),
		"nil custom Media": (*nilMedia)(nil),
	} {
		if _, err := newLedger(db, log, media); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
	if _, err := newLedger(db, log, &corestore.NoMedia{}); err != nil {
		t.Errorf("a non-nil *NoMedia: New = %v, want it built", err)
	}
}

// 🔴 The Store enforces a no-media claim itself (#986 review): a Media that
// embeds NoMedia but overrides its hooks with ones that do not probe is still
// refused, inside the transaction, once media rows appear, by the release
// check, the reclaim and the missing hook alike.
func TestTheStoreEnforcesANoMediaClaimItself(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, log := openDB(t)
	store, err := newLedger(db, log, overriding{})
	if err != nil {
		t.Fatalf("New on empty media tables = %v, want it built", err)
	}
	if err := ask(t, store, db); err != nil {
		t.Fatalf("asked with no media rows = %v, want no error", err)
	}
	seedMediaRow(t, db, "assets", "")
	if err := ask(t, store, db); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("the release check after an asset appeared = %v, want ErrMediaRowsPresent", err)
	}
	exec(t, db, `INSERT INTO peers (id, name, site, mode, is_self, created_at) VALUES ('self-peer', 'self', 'site-a', 'full', 1, ?)`, stamp)
	h := hashingMustParse(t, someBlob)
	if err := store.MarkMissing(ctx, h, time.Now()); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Fatalf("MarkMissing = %v, want ErrMediaRowsPresent from the store's probe", err)
	}
}

// 🔴 Under a no-media claim the reads that answer from its SQL fragments (the
// integrity read, the desired set) probe once per read, so a dry run's
// counts fail closed on a database where "no media" became false.
func TestNoMediaReadsFailClosed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, log := openDB(t)
	store, err := newLedger(db, log, corestore.NoMedia{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Blobs(ctx); err != nil {
		t.Fatalf("Blobs with no media rows = %v", err)
	}
	seedMediaRow(t, db, "scanned_files", "")
	if _, err := store.Blobs(ctx); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Errorf("Blobs = %v, want ErrMediaRowsPresent", err)
	}
	if _, err := store.Blob(ctx, hashingMustParse(t, someBlob)); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Errorf("Blob = %v, want ErrMediaRowsPresent", err)
	}
	if _, err := store.IsBlobDesired(ctx, someBlob); !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Errorf("IsBlobDesired = %v, want ErrMediaRowsPresent", err)
	}
	if _, err := store.PlanPeerConvergence(ctx, ""); err != nil && !errors.Is(err, corestore.ErrMediaRowsPresent) {
		t.Errorf("PlanPeerConvergence = %v, want nil (one peer: nothing to plan) or ErrMediaRowsPresent", err)
	}
}

// 🔴 MediaTables (#975 option c) makes no no-media claim: New builds it on a
// database whose media tables hold rows, and it answers from them: an asset
// keeps its blob referenced and desired, a missing asset is not desired.
func TestMediaTablesAnswersFromTheLegacyTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, log := openDB(t)
	seedMediaRow(t, db, "assets", "")
	store, err := newLedger(db, log, corestore.MediaTables{})
	if err != nil {
		t.Fatalf("New with MediaTables on a database with media rows = %v, want it built", err)
	}
	if desired, err := store.IsBlobDesired(ctx, someBlob); err != nil || !desired {
		t.Fatalf("IsBlobDesired(live asset) = %v, %v; want true", desired, err)
	}
	b, err := store.Blob(ctx, hashingMustParse(t, someBlob))
	if err != nil || b.References != 1 {
		t.Fatalf("Blob(asset) = %+v, %v; want one reference", b, err)
	}
	exec(t, db, `UPDATE assets SET missing_since = ? WHERE blob_hash = ?`, stamp, someBlob)
	if desired, err := store.IsBlobDesired(ctx, someBlob); err != nil || desired {
		t.Fatalf("IsBlobDesired(missing asset) = %v, %v; want false", desired, err)
	}
	if desired, err := store.IsBlobDesired(ctx, "blake3:"+strings.Repeat("b", 64)); err != nil || desired {
		t.Fatalf("IsBlobDesired(no asset) = %v, %v; want false", desired, err)
	}
}

func hashingMustParse(t *testing.T, h string) hashing.Hash {
	t.Helper()
	parsed, err := hashing.Parse(h)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// 🔴 OpenSharedChainLedger (#959), what the controller, the personal service
// and the CLI open, is built on a database whose media tables hold rows and
// answers from them: never NoMedia, which would refuse to open there, and
// would count the asset as nothing.
func TestTheSharedChainLedgerWeighsMediaRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, log := openDB(t)
	seedMediaRow(t, db, "assets", "")
	ledger, err := corestore.OpenSharedChainLedger(db, log, "peer-a", "site-a", nil)
	if err != nil {
		t.Fatalf("OpenSharedChainLedger on a database with media rows = %v, want it opened", err)
	}
	b, err := ledger.Blob(ctx, hashingMustParse(t, someBlob))
	if err != nil || b.References != 1 {
		t.Fatalf("Blob(asset) = %+v, %v; want the asset counted as one reference", b, err)
	}
	if self, err := ledger.SelfPeer(ctx); err != nil || self == "" {
		t.Fatalf("SelfPeer = %q, %v; want this node's row created", self, err)
	}
}

// recordingHandler is a slog handler that keeps every record's message.
type recordingHandler struct {
	mu   *sync.Mutex
	msgs *[]string
}

func (h recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	*h.msgs = append(*h.msgs, r.Message)
	return nil
}
func (h recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordingHandler) WithGroup(string) slog.Handler      { return h }

// 🔴 Establishing this node's identity (RecordSelfPublicKey, moved here in
// #959) publishes peer.identity_established to in-process subscribers and
// logs it, once: a second, identical record publishes and logs nothing.
func TestRecordingThePublicKeyPublishesAndLogsOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, log := openDB(t)
	var (
		mu   sync.Mutex
		msgs []string
	)
	ledger, err := corestore.OpenLedger(corestore.LedgerOptions{
		DB: db, Events: log, Name: "peer-a", Site: "site-a", Media: corestore.MediaTables{},
		Logger: slog.New(recordingHandler{mu: &mu, msgs: &msgs}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.SelfPeer(ctx); err != nil {
		t.Fatal(err)
	}
	sub := log.Subscribe(16, string(events.TypePeerIdentityEstablished))
	defer sub.Close()

	pub := []byte(strings.Repeat("k", 32))
	for range 2 {
		if err := ledger.RecordSelfPublicKey(ctx, "ed25519", pub); err != nil {
			t.Fatal(err)
		}
	}
	var published int
	for {
		select {
		case <-sub.Events():
			published++
			continue
		default:
		}
		break
	}
	if published != 1 {
		t.Errorf("%d peer.identity_established events published in-process, want 1", published)
	}
	mu.Lock()
	logged := 0
	for _, m := range msgs {
		if m == "established this peer's identity" {
			logged++
		}
	}
	mu.Unlock()
	if logged != 1 {
		t.Errorf("logged the established identity %d times, want 1 (messages: %q)", logged, msgs)
	}
}
