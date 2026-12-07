package corestore_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// The guards a ledger built without the media catalog needs (#975): it must
// not answer "no media" on a database that has media tables, and it must be
// able to create its own self peer row.

var mediaTables = []string{"assets", "derived_thumbnails", "scanned_files"}

// openDB opens a fresh, fully migrated database (the shared chain's schema,
// media tables included) and drops the media tables not in keep.
func openDB(t *testing.T, keep ...string) (*sqlite.DB, *events.Log) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "heyarr.db")
	testdb.WriteMigrated(t, path)
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, table := range mediaTables {
		if contains(keep, table) {
			continue
		}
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

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func newLedger(db *sqlite.DB, log *events.Log, refs corestore.MediaReferences) (*corestore.Store, error) {
	return corestore.New(corestore.Options{
		DB: db, Events: log, MediaReferences: refs,
		SelfPeer: func(context.Context) (string, error) { return "self-peer", nil },
	})
}

// 🔴 New refuses NoMediaReferences on a database that has any one media table,
// naming it, and builds the store on a database that has none.
func TestNoMediaReferencesIsRefusedWhereMediaTablesExist(t *testing.T) {
	t.Parallel()
	for _, table := range append([]string{"none"}, mediaTables...) {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			var keep []string
			if table != "none" {
				keep = []string{table}
			}
			db, log := openDB(t, keep...)
			_, err := newLedger(db, log, corestore.NoMediaReferences)
			if table == "none" {
				if err != nil {
					t.Fatalf("New on a database with no media tables = %v, want it built", err)
				}
				return
			}
			if !errors.Is(err, corestore.ErrMediaTablesPresent) || !strings.Contains(err.Error(), table) {
				t.Fatalf("New with only %s = %v, want ErrMediaTablesPresent naming it", table, err)
			}
		})
	}
}

// 🔴 The real migrated schema (the shared chain, which every database has
// today) carries all three media tables, so NoMediaReferences is refused on
// it. Any other check is not: the guard is about NoMediaReferences' claim.
func TestNoMediaReferencesIsRefusedOnTheSharedChainsSchema(t *testing.T) {
	t.Parallel()
	db, log := openDB(t, mediaTables...)
	_, err := newLedger(db, log, corestore.NoMediaReferences)
	if !errors.Is(err, corestore.ErrMediaTablesPresent) {
		t.Fatalf("New = %v, want ErrMediaTablesPresent", err)
	}
	for _, table := range mediaTables {
		if !strings.Contains(err.Error(), table) {
			t.Errorf("the refusal does not name %s: %v", table, err)
		}
	}
	if _, err := newLedger(db, log, answerNone); err != nil {
		t.Fatalf("New with another check = %v, want it built", err)
	}
}

// 🔴 NoMediaReferences checks again inside each transaction it is asked in, so
// a caller that wrapped it (which New cannot recognise) is refused at its
// first use, and so is a database that grew a media table after the store
// was built.
func TestNoMediaReferencesRefusesInsideTheTransaction(t *testing.T) {
	t.Parallel()
	ask := func(t *testing.T, store *corestore.Store, db *sqlite.DB) error {
		t.Helper()
		tx, err := db.Reader().BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		referenced, err := store.MediaReferencedTx(t.Context(), tx, "blake3:"+strings.Repeat("a", 64))
		if err == nil && referenced {
			t.Fatal("NoMediaReferences answered yes")
		}
		return err
	}

	t.Run("wrapped", func(t *testing.T) {
		t.Parallel()
		db, log := openDB(t, mediaTables...)
		wrapped := func(ctx context.Context, tx *sql.Tx, h string) (bool, error) {
			return corestore.NoMediaReferences(ctx, tx, h)
		}
		store, err := newLedger(db, log, wrapped)
		if err != nil {
			t.Fatalf("New with a wrapped NoMediaReferences = %v; it is not recognised at construction", err)
		}
		if err := ask(t, store, db); !errors.Is(err, corestore.ErrMediaTablesPresent) {
			t.Fatalf("asked inside a transaction = %v, want ErrMediaTablesPresent", err)
		}
	})

	t.Run("a media table created later", func(t *testing.T) {
		t.Parallel()
		db, log := openDB(t)
		store, err := newLedger(db, log, corestore.NoMediaReferences)
		if err != nil {
			t.Fatal(err)
		}
		if err := ask(t, store, db); err != nil {
			t.Fatalf("asked on a database with no media tables = %v, want no error", err)
		}
		if _, err := db.Writer().Exec(`CREATE TABLE scanned_files (blob_hash TEXT)`); err != nil {
			t.Fatal(err)
		}
		if err := ask(t, store, db); !errors.Is(err, corestore.ErrMediaTablesPresent) {
			t.Fatalf("asked after scanned_files appeared = %v, want ErrMediaTablesPresent", err)
		}
	})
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
