package corestore_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

type fixedClock struct{ t time.Time }

func (f fixedClock) Now() time.Time { return f.t }

// answerNone is a media check that finds nothing. It is not NoMediaReferences,
// which New refuses on this fully migrated schema (it has the media tables):
// these tests exercise the rest of the store, on the shared chain's schema.
func answerNone(context.Context, *sql.Tx, string) (bool, error) { return false, nil }

type harness struct {
	db     *sqlite.DB
	events *events.Log
	store  *corestore.Store
	asked  *int
}

func newHarness(t *testing.T) harness {
	t.Helper()
	path := filepath.Join(t.TempDir(), "heyarr.db")
	testdb.WriteMigrated(t, path)
	db, err := sqlite.Open(t.Context(), sqlite.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	log, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	asked := new(int)
	store, err := corestore.New(corestore.Options{
		DB: db, Events: log, MediaReferences: answerNone,
		Clock:    fixedClock{time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)},
		SelfPeer: func(context.Context) (string, error) { *asked++; return "self-peer", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return harness{db: db, events: log, store: store, asked: asked}
}

func (h harness) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.Reader().QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// The store refuses to be built without anything every call needs.
func TestNewRefusesAMissingDependency(t *testing.T) {
	h := newHarness(t)
	self := func(context.Context) (string, error) { return "", nil }
	for name, o := range map[string]corestore.Options{
		"no database":         {Events: h.events, SelfPeer: self, MediaReferences: answerNone},
		"no event log":        {DB: h.db, SelfPeer: self, MediaReferences: answerNone},
		"no self peer":        {DB: h.db, Events: h.events, MediaReferences: answerNone},
		"no media references": {DB: h.db, Events: h.events, SelfPeer: self},
	} {
		if _, err := corestore.New(o); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}

// A transfer whose bytes left the store before it was recorded wraps
// ErrBytesGone, the value catalog.ErrBytesGone and placementstore.ErrBytesGone
// also name, so a caller's errors.Is still holds after the moves (#959, #958).
// Nothing is recorded.
func TestATransferWhoseBytesAreGoneWrapsErrBytesGone(t *testing.T) {
	h := newHarness(t)
	hash := "0000000000000000000000000000000000000000000000000000000000000001"
	err := h.store.RecordBlobTransferred(t.Context(), corestore.BlobTransfer{
		BlobHash: hash, Bytes: 3,
		Present: func(context.Context) error { return errors.New("stat: no such file") },
	})
	if !errors.Is(err, corestore.ErrBytesGone) {
		t.Fatalf("RecordBlobTransferred = %v, want it to wrap ErrBytesGone", err)
	}
	if got := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ?`, hash); got != 0 {
		t.Errorf("%d blobs rows after a refused transfer, want 0 (one transaction)", got)
	}
}

// The store asks the catalog for this node's peer id on each use rather than
// keeping a copy of its own: the identity row and its cache stay the catalog's.
func TestTheStoreAsksForTheSelfPeer(t *testing.T) {
	h := newHarness(t)
	for range 2 {
		if _, err := h.store.BlobSources(t.Context(), "00"); err != nil {
			t.Fatalf("BlobSources: %v", err)
		}
	}
	if *h.asked != 2 {
		t.Errorf("SelfPeer asked %d times for two reads, want 2", *h.asked)
	}
}

// A management grant round-trips through the store, in one transaction with
// its event (Invariant 7), stamped with the injected clock.
func TestAManagementGrantRoundTrips(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	g, err := h.store.GrantManagement(ctx, "device-key-a", "laptop")
	if err != nil {
		t.Fatalf("GrantManagement: %v", err)
	}
	if !g.GrantedAt.Equal(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("granted at %v, want the injected clock's time", g.GrantedAt)
	}
	ok, err := h.store.ManagementAuthorized(ctx, "device-key-a")
	if err != nil || !ok {
		t.Fatalf("ManagementAuthorized = %v, %v; want true", ok, err)
	}
	if got := h.count(t, `SELECT count(*) FROM events WHERE type = ?`, string(events.TypeDeviceManagementGranted)); got != 1 {
		t.Errorf("%d grant events, want 1", got)
	}
	if revoked, err := h.store.RevokeManagement(ctx, "device-key-a"); err != nil || !revoked {
		t.Fatalf("RevokeManagement = %v, %v", revoked, err)
	}
	if ok, _ := h.store.ManagementAuthorized(ctx, "device-key-a"); ok {
		t.Error("still authorised after revocation")
	}
}
