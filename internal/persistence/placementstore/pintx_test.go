package placementstore_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/peer/placementwire"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
)

// Each pin write is one transaction with the catalog's part of it (#958): the
// pin row, the blob facts, release intent, its grace-window mark and every
// event commit together or not at all. These pin that down by failing each
// write just before its commit, and by the release outcomes that depend on
// the check running inside that transaction.

// dump is every row a pin write can touch, and the event count, as one string,
// so "nothing changed" is a comparison rather than a list of assertions that
// could miss a table.
func (h *harness) dump(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT blob_hash, peer_id, coalesce(provisional_until, ''), coalesce(uploader, '') FROM placement_pins ORDER BY 1, 2`,
		`SELECT hash, size, coalesce(unreferenced_since, '') FROM blobs ORDER BY 1`,
		`SELECT blob_hash, peer_id, state, bytes_present FROM replicas ORDER BY 1, 2`,
		`SELECT blob_hash, cause, source_peer_id, released_at FROM blob_releases ORDER BY 1`,
		`SELECT source_peer_id, blob_hash FROM peer_placements ORDER BY 1, 2`,
	} {
		h.dumpRows(t, &b, q)
		b.WriteString("--\n")
	}
	fmt.Fprintf(&b, "events %d\n", h.eventTotal(t))
	return b.String()
}

// dumpRows writes every row query returns to b, one line each.
func (h *harness) dumpRows(t *testing.T, b *strings.Builder, query string) {
	t.Helper()
	rows, err := h.db.Reader().Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(b, vals...)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// faultOnce is a fault hook that fails the next write at stage, once.
type faultOnce struct{ armed string }

func (f *faultOnce) hook(stage string) error {
	if stage != f.armed {
		return nil
	}
	f.armed = ""
	return errFault
}

// 🔴 A pin write that fails before its commit leaves nothing behind (no pin
// row, blob row, replica, release intent, grace-window mark or event), and
// the retry then applies exactly once.
func TestAFailedPinWriteLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		stage string
		setup func(t *testing.T, h *harness, self, blob string)
		write func(h *harness, self, blob string) error
		after func(t *testing.T, h *harness, self, blob string)
	}{
		{
			stage: "pin",
			// Released, so a pin has a release to clear.
			setup: func(t *testing.T, h *harness, self, blob string) {
				h.seedBlobs(t, blob)
				mustDo(t, h.store.PinPlacement(context.Background(), blob, self))
				mustDo(t, h.store.UnpinPlacement(context.Background(), blob, self))
				if h.releaseOf(t, blob).ReleasedAt.IsZero() {
					t.Fatal("setup: the unpin recorded no release")
				}
			},
			write: func(h *harness, self, blob string) error {
				return h.store.PinPlacement(context.Background(), blob, self)
			},
			after: func(t *testing.T, h *harness, self, blob string) {
				if !h.releaseOf(t, blob).ReleasedAt.IsZero() {
					t.Error("the retried pin left the release standing")
				}
			},
		},
		{
			stage: "unpin",
			setup: func(t *testing.T, h *harness, self, blob string) {
				h.seedBlobs(t, blob)
				mustDo(t, h.store.PinPlacement(context.Background(), blob, self))
			},
			write: func(h *harness, self, blob string) error {
				return h.store.UnpinPlacement(context.Background(), blob, self)
			},
			after: func(t *testing.T, h *harness, self, blob string) {
				if h.releaseOf(t, blob).ReleasedAt.IsZero() {
					t.Error("the retried unpin recorded no release")
				}
			},
		},
		{
			stage: "upload",
			setup: func(*testing.T, *harness, string, string) {},
			write: func(h *harness, self, blob string) error {
				return h.store.RecordVaultUpload(context.Background(), blob, 64, self,
					placementstore.UploadPin{Uploader: "exec-a", ProvisionalUntil: day}, nil)
			},
			after: func(t *testing.T, h *harness, self, blob string) {
				if exists, until := h.pinState(t, blob, self); !exists || until == "" {
					t.Errorf("after the retried upload: pin exists=%v until=%q, want a provisional pin", exists, until)
				}
			},
		},
		{
			stage: "confirm",
			setup: func(t *testing.T, h *harness, self, blob string) {
				h.uploadPin(t, blob, self, "exec-a", day)
			},
			write: func(h *harness, self, blob string) error {
				_, err := h.store.ConfirmUploadPins(context.Background(), self, []string{blob}, "exec-a", true)
				return err
			},
			after: func(t *testing.T, h *harness, self, blob string) {
				if _, until := h.pinState(t, blob, self); until != "" {
					t.Errorf("after the retried confirm the pin is still provisional until %s", until)
				}
			},
		},
		{
			stage: "expire",
			setup: func(t *testing.T, h *harness, self, blob string) {
				h.uploadPin(t, blob, self, "exec-a", day)
			},
			write: func(h *harness, _, _ string) error {
				_, err := h.store.ExpireProvisionalPins(context.Background(), day.Add(time.Minute))
				return err
			},
			after: func(t *testing.T, h *harness, self, blob string) {
				if exists, _ := h.pinState(t, blob, self); exists {
					t.Error("the retried expiry left the pin")
				}
				if h.releaseOf(t, blob).ReleasedAt.IsZero() {
					t.Error("the retried expiry recorded no release")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.stage, func(t *testing.T) {
			t.Parallel()
			fault := &faultOnce{}
			h := newHarnessWith(t, fault.hook)
			self := h.seedRemotePeer(t)
			blob := hashOf('a')
			tc.setup(t, h, self, blob)

			before := h.dump(t)
			fault.armed = tc.stage
			if err := tc.write(h, self, blob); !errors.Is(err, errFault) {
				t.Fatalf("write with a fault before commit: err = %v, want the fault", err)
			}
			if fault.armed != "" {
				t.Fatalf("the %s write never reached its fault hook", tc.stage)
			}
			if after := h.dump(t); after != before {
				t.Fatalf("a failed %s changed the database:\nbefore:\n%s\nafter:\n%s", tc.stage, before, after)
			}

			mustDo(t, tc.write(h, self, blob))
			applied := h.dump(t)
			if applied == before {
				t.Fatalf("the retried %s changed nothing", tc.stage)
			}
			tc.after(t, h, self, blob)
		})
	}
}

// 🔴 Pinned, released, pinned again: the second pin clears the release in its
// own transaction (blob.release_cleared, why "pinned"), and the next unpin
// records a fresh one (#779).
func TestPinningAgainAfterAReleaseClearsIt(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	blob := hashOf('a')
	h.seedBlobs(t, blob)

	mustDo(t, h.store.PinPlacement(ctx, blob, self))
	mustDo(t, h.store.UnpinPlacement(ctx, blob, self))
	if h.releaseOf(t, blob).ReleasedAt.IsZero() {
		t.Fatal("unpinning the only pin recorded no release")
	}
	// A sweep marked it unreferenced in the meantime.
	h.exec(t, `UPDATE blobs SET unreferenced_since = ? WHERE hash = ?`, stamp, blob)

	mustDo(t, h.store.PinPlacement(ctx, blob, remotePeer))
	if b := h.releaseOf(t, blob); !b.ReleasedAt.IsZero() {
		t.Fatalf("pinned again, the release still stands: %+v", b)
	}
	if n := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ? AND unreferenced_since IS NOT NULL`, blob); n != 0 {
		t.Error("pinned again, the old grace-window mark still stands")
	}
	cleared := h.eventPayloads(t, events.TypeBlobReleaseCleared)
	if len(cleared) != 1 || cleared[0]["why"] != "pinned" {
		t.Fatalf("release_cleared events = %v, want one with why=pinned", cleared)
	}

	// The same pin again is a no-op: no second clear.
	mustDo(t, h.store.PinPlacement(ctx, blob, remotePeer))
	if got := h.eventsOfType(t, events.TypeBlobReleaseCleared); got != 1 {
		t.Errorf("%d release_cleared events after a repeated pin, want 1", got)
	}

	mustDo(t, h.store.UnpinPlacement(ctx, blob, remotePeer))
	if h.releaseOf(t, blob).ReleasedAt.IsZero() {
		t.Fatal("unpinned again, no fresh release")
	}
	if got := h.eventsOfType(t, events.TypeBlobReleased); got != 2 {
		t.Errorf("%d blob.released events, want 2 (one per release)", got)
	}
}

// 🔴 A blob both pinned and taken from a sibling is released only when the
// last of the two goes, in either order, and the release names whichever
// went last (#779, ADR-0114).
func TestAPinAndATakenPlacementReleaseOnlyWhenBothAreGone(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"withdraw then unpin", "unpin then withdraw"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t)
			ctx := context.Background()
			self := h.seedRemotePeer(t)
			blob := hashOf('a')
			h.seedBlobs(t, blob)
			mustDo(t, h.store.PinPlacement(ctx, blob, self))
			take := []placementwire.Entry{{BlobHash: blob, Size: 1024, Held: true}}
			if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, take); err != nil {
				t.Fatal(err)
			}

			withdraw := func() {
				if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, nil); err != nil {
					t.Fatal(err)
				}
			}
			unpin := func() { mustDo(t, h.store.UnpinPlacement(ctx, blob, self)) }
			first, second, wantCause := withdraw, unpin, "unpinned"
			if order == "unpin then withdraw" {
				first, second, wantCause = unpin, withdraw, "withdrawn"
			}

			first()
			if b := h.releaseOf(t, blob); !b.ReleasedAt.IsZero() {
				t.Fatalf("released while the other want still stands: %+v", b)
			}
			second()
			var cause string
			if err := h.db.Reader().QueryRow(`SELECT cause FROM blob_releases WHERE blob_hash = ?`, blob).Scan(&cause); err != nil {
				t.Fatalf("no release once both wants went: %v", err)
			}
			if cause != wantCause {
				t.Errorf("release cause = %q, want %q", cause, wantCause)
			}
		})
	}
}

// 🔴 An expired provisional pin on library media removes the pin but records
// no release: the scanned library file is read in the expiry's own
// transaction, so media is never handed to GC (#714, #779).
func TestAnExpiredPinOnLibraryMediaReleasesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	day := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	media, vault := hashOf('e'), hashOf('f')
	h.seedBlobs(t, media)
	h.exec(t, `INSERT INTO libraries (id, name, content_type, enabled, created_at)
		VALUES ('lib-1', 'Films', 'movie', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO library_roots (id, library_id, path, ingest_mode, enabled, created_at)
		VALUES ('root-1', 'lib-1', '/srv/films', 'link', 1, ?)`, stamp)
	h.exec(t, `INSERT INTO scanned_files (root_id, path, size, mtime_ns, blob_hash, scanned_at)
		VALUES ('root-1', 'film.mkv', 1024, 1, ?, ?)`, media, stamp)
	h.uploadPin(t, media, self, "exec-a", day)
	h.uploadPin(t, vault, self, "exec-a", day)

	n, err := h.store.ExpireProvisionalPins(ctx, day.Add(time.Minute))
	if err != nil || n != 2 {
		t.Fatalf("expiry = (%d, %v), want (2, nil)", n, err)
	}
	if got := h.count(t, `SELECT count(*) FROM blob_releases WHERE blob_hash = ?`, media); got != 0 {
		t.Error("an expired pin on library media recorded a release")
	}
	if h.releaseOf(t, vault).ReleasedAt.IsZero() {
		t.Error("the expired vault pin recorded no release")
	}
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// eventPayloads is every event of one type's payload, oldest first.
func (h *harness) eventPayloads(t *testing.T, eventType string) []map[string]any {
	t.Helper()
	evs, err := h.events.Since(context.Background(), 0, []string{eventType}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]map[string]any, 0, len(evs))
	for _, ev := range evs {
		var p map[string]any
		if err := json.Unmarshal(ev.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}
