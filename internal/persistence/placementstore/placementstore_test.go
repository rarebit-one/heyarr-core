package placementstore_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/void-which-binds-go/hashing"

	"github.com/rarebit-one/heyarr-core/fabric/peer/placementwire"
	"github.com/rarebit-one/heyarr-core/internal/domain/replication"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/corestore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/placementstore"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/testutil/testdb"
)

// Two-site placement against a real database (ADR-0114): the catalog, the
// event log and this store over one migrated SQLite file, as the personal
// profile builds them. The planner and GC that read taken placements are the
// catalog's, so these drive both.

const (
	stamp = "2026-08-01T00:00:00Z"
	// remotePeer is a peer that is emphatically not this node.
	remotePeer = "01990000-0000-7000-8000-0000000remot"
)

// all is the whole hash space as one range.
var all = placementwire.Range{}

// errFault is the fault a test injects before a store write commits.
var errFault = errors.New("injected fault")

type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

type harness struct {
	db     *sqlite.DB
	cat    *catalog.Catalog
	events *events.Log
	store  *placementstore.Store
	// ledgerStore is the bare ledger, on a newLedgerHarness only.
	ledgerStore *corestore.Store
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWith(t, nil)
}

// newHarnessWith builds the harness with a fault hook on the store's write
// transactions.
func newHarnessWith(t *testing.T, fault func(stage string) error) *harness {
	t.Helper()
	db := testdb.Migrated(t)
	clock := fixedClock{t: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}
	eventLog, err := events.New(events.Options{Writer: db.Writer(), Reader: db.Reader(), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.New(catalog.Options{
		DB: db, Events: eventLog, PeerName: "test", PeerSite: "test-site", Clock: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := placementstore.New(placementstore.Options{
		DB: db, Events: eventLog, Ledger: cat, Clock: clock, Fault: fault,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{db: db, cat: cat, events: eventLog, store: store}
}

func (h *harness) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := h.db.Writer().Exec(query, args...); err != nil {
		t.Fatalf("seeding (%s): %v", query, err)
	}
}

// seedRemotePeer enrols a second peer, and asserts it is not the self peer.
func (h *harness) seedRemotePeer(t *testing.T) string {
	t.Helper()
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES (?, 'remote-peer', 'site-b', 'full', 0, ?, ?)`, remotePeer, stamp, stamp)
	self, err := h.cat.SelfPeer(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if self == remotePeer {
		t.Fatalf("the fixture's remote peer IS the self peer (%s); nothing below would prove anything", self)
	}
	return self
}

// seedBlobs gives the catalog blob rows to hang replicas from.
func (h *harness) seedBlobs(t *testing.T, hashes ...string) {
	t.Helper()
	for _, hash := range hashes {
		h.exec(t, `INSERT INTO blobs (hash, size, first_seen_at) VALUES (?, 1024, ?)`, hash, stamp)
	}
}

func (h *harness) eventsOfType(t *testing.T, eventType string) int {
	t.Helper()
	evs, err := h.events.Since(context.Background(), 0, []string{eventType}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func hashOf(c byte) string { return "blake3:" + strings.Repeat(string(c), 64) }

// refCount is how many references GC counts for a blob (catalog.Blobs).
func refCount(t *testing.T, h *harness, hash string) int {
	t.Helper()
	blobs, err := h.cat.Blobs(context.Background())
	if err != nil {
		t.Fatalf("Blobs: %v", err)
	}
	for _, b := range blobs {
		if b.Hash.String() == hash {
			return b.References
		}
	}
	t.Fatalf("blob %s not listed", hash)
	return -1
}

func gapPairs(gaps []replication.Gap) []string {
	out := make([]string, 0, len(gaps))
	for _, g := range gaps {
		out = append(out, g.BlobHash+"@"+g.PeerID)
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// holdOn records a present replica of blob on peer.
func (h *harness) holdOn(t *testing.T, blob, peer string) {
	t.Helper()
	h.exec(t, `INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, updated_at)
		VALUES (?, ?, 'present', 1024, ?)`, blob, peer, stamp)
}

func hashesOf(es []placementwire.Entry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.BlobHash
	}
	return out
}

// TestOfferPlacements is the source's half (ADR-0114): what this node offers an
// asking peer. A device pin naming the asker is offered to any asker; an
// upload's self-pin only to a configured sibling; a pinned blob this node lost
// is still offered, marked not held; and never a placement this node took from
// someone else.
func TestOfferPlacements(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)

	devicePinned := hashOf('a') // pinned by a device to the remote peer
	uploaded := hashOf('b')     // an upload here: pinned to self
	notHeld := hashOf('c')      // pinned to self, but the bytes are not here
	h.seedBlobs(t, devicePinned, uploaded, notHeld)
	h.holdOn(t, devicePinned, self)
	h.holdOn(t, uploaded, self)
	for _, pin := range [][2]string{{devicePinned, remotePeer}, {uploaded, self}, {notHeld, self}} {
		if err := h.store.PinPlacement(ctx, pin[0], pin[1]); err != nil {
			t.Fatal(err)
		}
	}
	// A blob this node TOOK from the remote peer and now holds: never offered
	// back, or the two sites would keep each other's pins alive forever.
	taken := hashOf('d')
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all,
		[]placementwire.Entry{{BlobHash: taken, Size: 1024, Held: true}}); err != nil {
		t.Fatal(err)
	}
	h.holdOn(t, taken, self)

	got, err := h.store.OfferPlacements(ctx, remotePeer, false, all)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{devicePinned}; !equalStrings(hashesOf(got), want) {
		t.Fatalf("offered to a non-sibling = %v, want %v", hashesOf(got), want)
	}

	got, err = h.store.OfferPlacements(ctx, remotePeer, true, all)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{devicePinned, uploaded, notHeld}; !equalStrings(hashesOf(got), want) {
		t.Fatalf("offered to a sibling = %v, want %v", hashesOf(got), want)
	}
	for _, e := range got {
		if want := e.BlobHash != notHeld; e.Held != want {
			t.Fatalf("offer of %s says held=%v, want %v", e.BlobHash, e.Held, want)
		}
	}

	got, err = h.store.OfferPlacements(ctx, remotePeer, true, placementwire.Range{Lo: "b", Hi: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{uploaded}; !equalStrings(hashesOf(got), want) {
		t.Fatalf("offered in [b, c) = %v, want %v", hashesOf(got), want)
	}
}

// TestReplacePlacementsTakesAndWithdraws is the destination's half: taking an
// offer records the placement, a blobs row from the size hint and the source's
// present replica, so the planner can name the source; a later answer without
// it withdraws only the placement; and a range replace never touches another
// range.
func TestReplacePlacementsTakesAndWithdraws(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)

	a, f := hashOf('a'), hashOf('f')
	rA := placementwire.Range{Lo: "a", Hi: "b"}
	rF := placementwire.Range{Lo: "f"}
	added, removed, err := h.store.ReplacePlacements(ctx, remotePeer, rA, []placementwire.Entry{{BlobHash: a, Size: 77, Held: true}})
	if err != nil || added != 1 || removed != 0 {
		t.Fatalf("take: added=%d removed=%d err=%v, want 1, 0", added, removed, err)
	}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, rF, []placementwire.Entry{{BlobHash: f, Size: 5, Held: true}}); err != nil {
		t.Fatal(err)
	}

	// The planner pulls a, here, from the remote peer.
	plan, err := h.cat.PlanPeerConvergence(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := gapPairs(plan.Gaps), []string{a + "@" + self, f + "@" + self}; !equalStrings(got, want) {
		t.Fatalf("gaps = %v, want %v", got, want)
	}
	// The source's own claim, which is what BlobSources ranks from.
	var state string
	if err := h.db.Reader().QueryRow(`SELECT state FROM replicas WHERE blob_hash = ? AND peer_id = ?`,
		a, remotePeer).Scan(&state); err != nil || state != "present" {
		t.Fatalf("the source's replica of a taken blob = %q, %v, want present", state, err)
	}
	if n := h.eventsOfType(t, events.TypeSyncPlacementsExchanged); n != 2 {
		t.Fatalf("sync.placements_exchanged = %d, want 2", n)
	}

	// The same answer again changes nothing and emits nothing.
	added, removed, err = h.store.ReplacePlacements(ctx, remotePeer, rA, []placementwire.Entry{{BlobHash: a, Size: 77, Held: true}})
	if err != nil || added != 0 || removed != 0 {
		t.Fatalf("repeat: added=%d removed=%d err=%v, want 0, 0", added, removed, err)
	}
	if n := h.eventsOfType(t, events.TypeSyncPlacementsExchanged); n != 2 {
		t.Fatalf("a repeated answer emitted: sync.placements_exchanged = %d, want 2", n)
	}

	// Withdrawn from [a, b): only a goes; f in another range stays.
	_, removed, err = h.store.ReplacePlacements(ctx, remotePeer, rA, nil)
	if err != nil || removed != 1 {
		t.Fatalf("withdraw: removed=%d err=%v, want 1", removed, err)
	}
	taken, err := h.store.TakenPlacements(ctx, remotePeer, all)
	if err != nil {
		t.Fatal(err)
	}
	if len(taken) != 1 || taken[0].BlobHash != f || !taken[0].Held {
		t.Fatalf("taken after withdrawal = %+v, want only %s, held by the source", taken, f)
	}

	// An entry outside the range it claims to answer is refused.
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, rA,
		[]placementwire.Entry{{BlobHash: f, Size: 5, Held: true}}); err == nil {
		t.Fatal("an entry outside the range was accepted")
	}
}

// TestATakenPlacementRetainsItsBytes is the sabotage target (invariant 8): a
// blob this node took from a sibling has no asset and no local pin, so GC must
// count the taken placement as a reference or it reclaims bytes the other site
// is relying on this node to keep. It is also a vault blob, so a restricted
// principal may read it here (ADR-0104).
func TestATakenPlacementRetainsItsBytes(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	blob := hashOf('e')
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all,
		[]placementwire.Entry{{BlobHash: blob, Size: 1024, Held: true}}); err != nil {
		t.Fatal(err)
	}
	if n := refCount(t, h, blob); n != 1 {
		t.Fatalf("references = %d, want 1 (the taken placement)", n)
	}
	b, err := h.cat.Blob(ctx, hashing.MustParse(blob))
	if err != nil || b.References != 1 {
		t.Fatalf("Blob().References = %d, %v, want 1", b.References, err)
	}
	pinned, err := h.cat.SelfPinnedHashes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pinned[blob]; !ok {
		t.Fatal("a taken placement is not spared by the orphan sweep")
	}
	vault, err := h.cat.IsVaultBlob(ctx, blob)
	if err != nil || !vault {
		t.Fatalf("IsVaultBlob = %v, %v, want true", vault, err)
	}

	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, nil); err != nil {
		t.Fatal(err)
	}
	if n := refCount(t, h, blob); n != 0 {
		t.Fatalf("references after withdrawal = %d, want 0 (GC's grace window takes it from here)", n)
	}
}

// TestPlacementStatusOf reads where a blob is wanted and held: a self-pinned
// blob is wanted at the configured siblings too; another peer's copy counts only
// while its claim is fresh; and sites are failure domains, not peers.
func TestPlacementStatusOf(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	blob := hashOf('7')
	h.seedBlobs(t, blob)
	h.holdOn(t, blob, self)
	if err := h.store.PinPlacement(ctx, blob, self); err != nil {
		t.Fatal(err)
	}

	st, err := h.store.PlacementStatusOf(ctx, blob, []string{remotePeer})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{self, remotePeer}; !equalStrings(st.PinnedTo, want) {
		t.Fatalf("pinned_to = %v, want %v", st.PinnedTo, want)
	}
	if want := []string{self}; !equalStrings(st.HeldAt, want) || st.Sites != 1 {
		t.Fatalf("held_at = %v (sites %d), want %v at 1 site", st.HeldAt, st.Sites, want)
	}

	// The remote copy is recorded but never confirmed: not counted.
	h.holdOn(t, blob, remotePeer)
	if st, _ = h.store.PlacementStatusOf(ctx, blob, nil); st.Sites != 1 {
		t.Fatalf("an unconfirmed remote claim counted: sites = %d, want 1", st.Sites)
	}
	// Confirmed just now (the harness clock): two sites.
	h.exec(t, `UPDATE replicas SET reported_at = ? WHERE peer_id = ?`, stamp, remotePeer)
	if st, _ = h.store.PlacementStatusOf(ctx, blob, nil); st.Sites != 2 || len(st.HeldAt) != 2 {
		t.Fatalf("held_at = %v, sites = %d, want both peers at 2 sites", st.HeldAt, st.Sites)
	}
	// A third copy at the remote peer's own site adds a peer, not a site.
	h.exec(t, `INSERT INTO peers (id, name, site, mode, is_self, created_at, enrolled_at)
		VALUES ('same-site-peer', 'twin', 'site-b', 'full', 0, ?, ?)`, stamp, stamp)
	h.exec(t, `INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, reported_at, updated_at)
		VALUES (?, 'same-site-peer', 'present', 1024, ?, ?)`, blob, stamp, stamp)
	if st, _ = h.store.PlacementStatusOf(ctx, blob, nil); st.Sites != 2 || len(st.HeldAt) != 3 {
		t.Fatalf("held_at = %v, sites = %d, want 3 peers at 2 sites", st.HeldAt, st.Sites)
	}
}

// TestAnOfferReconfirmsAReplicaMarkedMissing: the source's replica was marked
// missing meanwhile (a failed read), and the source still offers the blob as
// held. Its answer moves the replica back to present, so this node can plan a
// pull from it again.
func TestAnOfferReconfirmsAReplicaMarkedMissing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	blob := hashOf('4')
	r := placementwire.Range{Lo: "4", Hi: "5"}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, r,
		[]placementwire.Entry{{BlobHash: blob, Size: 8, Held: true}}); err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE replicas SET state = 'missing' WHERE peer_id = ?`, remotePeer)
	before := h.eventsOfType(t, events.TypeReplicaPresent)
	if err := h.store.ConfirmOffered(ctx, remotePeer, r); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := h.db.Reader().QueryRow(`SELECT state FROM replicas WHERE peer_id = ?`, remotePeer).Scan(&state); err != nil || state != "present" {
		t.Fatalf("the source's replica = %q, %v, want present again", state, err)
	}
	if n := h.eventsOfType(t, events.TypeReplicaPresent); n != before+1 {
		t.Fatalf("replica.present events = %d, want %d: the transition must emit", n, before+1)
	}
}

// TestAVerifiedTransferCorrectsAnOfferedSize: an offer's size is a hint; the
// length of bytes that verified by digest replaces it, so a later piece
// transfer does not plan from a sibling's mistake.
func TestAVerifiedTransferCorrectsAnOfferedSize(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	blob := hashOf('3')
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all,
		[]placementwire.Entry{{BlobHash: blob, Size: 999, Held: true}}); err != nil {
		t.Fatal(err)
	}
	if err := h.cat.RecordBlobTransferred(ctx, catalog.BlobTransfer{
		BlobHash: blob, SourcePeerID: remotePeer, DestinationPeerID: self, Bytes: 1024,
	}); err != nil {
		t.Fatal(err)
	}
	var size int64
	if err := h.db.Reader().QueryRow(`SELECT size FROM blobs WHERE hash = ?`, blob).Scan(&size); err != nil || size != 1024 {
		t.Fatalf("blobs.size = %d, %v, want the verified 1024", size, err)
	}
	if n := h.eventsOfType(t, events.TypeBlobSizeCorrected); n != 1 {
		t.Fatalf("blob.size_corrected = %d, want 1", n)
	}
}

// TestASourceThatLosesItsCopyKeepsThePlacement is the review's case: the source
// lost or quarantined its copy and still wants the blob kept. The placement
// stays (this node's copy may be the only good one), the source's replica moves
// to missing, and with no other holder the pull is not planned to fail forever.
func TestASourceThatLosesItsCopyKeepsThePlacement(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	blob := hashOf('5')
	r := placementwire.Range{Lo: "5", Hi: "6"}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, r,
		[]placementwire.Entry{{BlobHash: blob, Size: 8, Held: true}}); err != nil {
		t.Fatal(err)
	}
	added, removed, err := h.store.ReplacePlacements(ctx, remotePeer, r,
		[]placementwire.Entry{{BlobHash: blob, Size: 8, Held: false}})
	if err != nil || added != 0 || removed != 0 {
		t.Fatalf("a hold change: added=%d removed=%d err=%v, want 0, 0", added, removed, err)
	}
	var state string
	if err := h.db.Reader().QueryRow(`SELECT state FROM replicas WHERE blob_hash = ? AND peer_id = ?`,
		blob, remotePeer).Scan(&state); err != nil || state != "missing" {
		t.Fatalf("the source's replica = %q, %v, want missing", state, err)
	}
	if n := refCount(t, h, blob); n != 1 {
		t.Fatalf("references = %d, want 1: the placement still retains it", n)
	}
	plan, err := h.cat.PlanPeerConvergence(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Gaps) != 0 {
		t.Fatalf("gaps = %v, want none while no peer holds it", gapPairs(plan.Gaps))
	}

	// This node holds it: it is now the source the sibling heals from, and the
	// sibling's own self-pin is a gap THERE, which its queue plans.
	h.holdOn(t, blob, self)
	claim, err := h.store.HeldClaim(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if len(claim) != 1 || claim[0].BlobHash != blob {
		t.Fatalf("held claim = %+v, want the taken blob this node holds", claim)
	}
}

// TestUnlistingASiblingDropsWhatItOffered: a node keeps only what its configured
// siblings offered. A peer it stopped listing is released, and its bytes go by
// GC's grace window.
func TestUnlistingASiblingDropsWhatItOffered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	blob := hashOf('6')
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all,
		[]placementwire.Entry{{BlobHash: blob, Size: 8, Held: true}}); err != nil {
		t.Fatal(err)
	}
	n, err := h.store.DropPlacementsFromOthers(ctx, []string{remotePeer})
	if err != nil || n != 0 {
		t.Fatalf("keeping the listed sibling dropped %d, %v, want 0", n, err)
	}
	n, err = h.store.DropPlacementsFromOthers(ctx, nil)
	if err != nil || n != 1 {
		t.Fatalf("unlisting every sibling dropped %d, %v, want 1", n, err)
	}
	if refs := refCount(t, h, blob); refs != 0 {
		t.Fatalf("references = %d after unlisting, want 0", refs)
	}
}

// TestARestatedSizeIsKeptAsOffered: a source correcting an offered size without
// changing its hold is recorded, so the next exchange's digest matches the
// source's and the range is not resent in full every cycle.
func TestARestatedSizeIsKeptAsOffered(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	blob := hashOf('2')
	r := placementwire.Range{Lo: "2", Hi: "3"}
	for _, size := range []int64{999, 1024} {
		if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, r,
			[]placementwire.Entry{{BlobHash: blob, Size: size, Held: true}}); err != nil {
			t.Fatal(err)
		}
	}
	taken, err := h.store.TakenPlacements(ctx, remotePeer, r)
	if err != nil {
		t.Fatal(err)
	}
	offered := []placementwire.Entry{{BlobHash: blob, Size: 1024, Held: true}}
	if placementwire.Digest(taken) != placementwire.Digest(offered) {
		t.Fatalf("taken = %+v, want it restated as %+v", taken, offered)
	}
}

// TestPlacementDriftCountsWhatIsNotYetAtBothSites: an upload a sibling has not
// confirmed is behind; a taken placement not held here is behind, and
// unservable while no peer holds it.
func TestPlacementDriftCountsWhatIsNotYetAtBothSites(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	self := h.seedRemotePeer(t)
	// A usable source, as BlobSources ranks them: dialable and pinned.
	h.exec(t, `UPDATE peers SET endpoint = 'https://peer-b.invalid:7780', public_key = ? WHERE id = ?`,
		make([]byte, 32), remotePeer)
	up := hashOf('1')
	h.seedBlobs(t, up)
	h.holdOn(t, up, self)
	if err := h.store.PinPlacement(ctx, up, self); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, []placementwire.Entry{
		{BlobHash: hashOf('8'), Size: 8, Held: true}, {BlobHash: hashOf('9'), Size: 8, Held: false},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := h.store.PlacementDrift(ctx, []string{remotePeer})
	if err != nil {
		t.Fatal(err)
	}
	want := placementstore.PlacementCounts{Uploads: 1, UploadsBehind: 1, Taken: 2, TakenBehind: 2, TakenUnservable: 1}
	if got != want {
		t.Fatalf("drift = %+v, want %+v", got, want)
	}

	// The sibling confirms the upload; this node pulls one taken blob.
	h.exec(t, `INSERT INTO replicas (blob_hash, peer_id, state, bytes_present, reported_at, updated_at)
		VALUES (?, ?, 'present', 1024, ?, ?)`, up, remotePeer, stamp, stamp)
	h.holdOn(t, hashOf('8'), self)
	got, err = h.store.PlacementDrift(ctx, []string{remotePeer})
	if err != nil {
		t.Fatal(err)
	}
	want = placementstore.PlacementCounts{Uploads: 1, UploadsBehind: 0, Taken: 2, TakenBehind: 1, TakenUnservable: 1}
	if got != want {
		t.Fatalf("after convergence drift = %+v, want %+v", got, want)
	}

	// This site loses its copy of the upload; the sibling still holds one.
	// Only one site has the bytes now, so the upload is behind again.
	h.exec(t, `UPDATE replicas SET state = 'missing' WHERE blob_hash = ? AND peer_id = ?`, up, self)
	got, err = h.store.PlacementDrift(ctx, []string{remotePeer})
	if err != nil {
		t.Fatal(err)
	}
	if got.UploadsBehind != 1 || got.Uploads != 1 {
		t.Fatalf("after a local loss drift = %+v, want the upload counted and behind", got)
	}

	// Held here again, and the sibling turns out to share this node's site:
	// one failure domain, so still behind.
	h.exec(t, `UPDATE replicas SET state = 'present' WHERE blob_hash = ? AND peer_id = ?`, up, self)
	h.exec(t, `UPDATE peers SET site = (SELECT site FROM peers WHERE is_self = 1) WHERE id = ?`, remotePeer)
	if got, err = h.store.PlacementDrift(ctx, []string{remotePeer}); err != nil || got.UploadsBehind != 1 {
		t.Fatalf("a same-site sibling: drift = %+v, %v, want the upload behind", got, err)
	}

	// Back at its own site but demoted from Full: not a placement sibling now.
	h.exec(t, `UPDATE peers SET site = 'site-b', mode = 'cache' WHERE id = ?`, remotePeer)
	if got, err = h.store.PlacementDrift(ctx, []string{remotePeer}); err != nil || got.UploadsBehind != 1 {
		t.Fatalf("a non-Full sibling: drift = %+v, %v, want the upload behind", got, err)
	}
}

func (h *harness) eventTotal(t *testing.T) int {
	t.Helper()
	evs, err := h.events.Since(context.Background(), 0, nil, 10000)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func (h *harness) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := h.db.Reader().QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("counting (%s): %v", query, err)
	}
	return n
}

// TestAFailedReplaceLeavesNothingBehind is ReplacePlacements' one transaction
// (ADR-0114, invariant 7): a replace that fails before its commit leaves no
// taken placement, no adopted blob, no source replica, no release intent and no
// event, though every one of them had been written inside it. The catalog's
// part (TakePlacementTx, WithdrawPlacementTx) runs in the store's transaction,
// so it rolls back with it. Retried, the same answer then applies exactly once.
func TestAFailedReplaceLeavesNothingBehind(t *testing.T) {
	t.Parallel()
	armed := false
	h := newHarnessWith(t, func(stage string) error {
		if armed && stage == "commit" {
			return errFault
		}
		return nil
	})
	ctx := context.Background()
	h.seedRemotePeer(t)
	kept, withdrawn, fresh := hashOf('1'), hashOf('2'), hashOf('3')
	first := []placementwire.Entry{{BlobHash: kept, Size: 1024, Held: true}, {BlobHash: withdrawn, Size: 1024, Held: true}}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, first); err != nil {
		t.Fatal(err)
	}
	before, releases := h.eventTotal(t), h.count(t, `SELECT count(*) FROM blob_releases`)

	// The next answer withdraws one placement (release intent: nothing else
	// wants it) and offers a blob this node has never seen (an adopted row, a
	// source replica, blob.created).
	next := []placementwire.Entry{{BlobHash: kept, Size: 1024, Held: true}, {BlobHash: fresh, Size: 2048, Held: true}}
	armed = true
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, next); !errors.Is(err, errFault) {
		t.Fatalf("replace with a fault before commit: err = %v, want the fault", err)
	}

	taken, err := h.store.TakenPlacements(ctx, remotePeer, all)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{kept, withdrawn}; !equalStrings(hashesOf(taken), want) {
		t.Fatalf("taken after a failed replace = %v, want %v (unchanged)", hashesOf(taken), want)
	}
	if n := h.count(t, `SELECT count(*) FROM blobs WHERE hash = ?`, fresh); n != 0 {
		t.Fatalf("a failed replace adopted a blob row for %s", fresh)
	}
	if n := h.count(t, `SELECT count(*) FROM replicas WHERE blob_hash = ?`, fresh); n != 0 {
		t.Fatalf("a failed replace recorded the source's replica of %s", fresh)
	}
	if n := h.count(t, `SELECT count(*) FROM blob_releases`); n != releases {
		t.Fatalf("release rows after a failed replace = %d, want %d", n, releases)
	}
	if n := h.eventTotal(t); n != before {
		t.Fatalf("events after a failed replace = %d, want %d (none committed)", n, before)
	}

	// Retried, it applies once: one placement added, one withdrawn, and the
	// withdrawn blob's release recorded with its event.
	armed = false
	added, removed, err := h.store.ReplacePlacements(ctx, remotePeer, all, next)
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 || removed != 1 {
		t.Fatalf("retried replace = +%d -%d, want +1 -1", added, removed)
	}
	if n := h.count(t, `SELECT count(*) FROM blob_releases WHERE blob_hash = ? AND cause = 'withdrawn' AND source_peer_id = ?`,
		withdrawn, remotePeer); n != 1 {
		t.Fatalf("release rows for the withdrawn blob = %d, want 1", n)
	}
	if n := h.eventsOfType(t, events.TypeBlobReleased); n != 1 {
		t.Fatalf("blob.released = %d, want 1", n)
	}
	if n := h.eventsOfType(t, events.TypeBlobCreated); n != 3 {
		t.Fatalf("blob.created = %d, want 3 (two taken first, one on the retry)", n)
	}
}

// TestARepeatedReplaceChangesNothing: an exchange that is lost and asked
// again, or answered twice, is the same answer applied again (ADR-0114, §75).
// The second application adds and removes nothing, writes no event, and leaves
// the release it recorded the first time exactly as it was.
func TestARepeatedReplaceChangesNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	a, b := hashOf('4'), hashOf('5')
	both := []placementwire.Entry{{BlobHash: a, Size: 1024, Held: true}, {BlobHash: b, Size: 1024, Held: false}}
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, both); err != nil {
		t.Fatal(err)
	}
	onlyA := both[:1]
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, onlyA); err != nil {
		t.Fatal(err)
	}
	var releasedAt string
	if err := h.db.Reader().QueryRow(`SELECT released_at FROM blob_releases WHERE blob_hash = ?`, b).Scan(&releasedAt); err != nil {
		t.Fatalf("the withdrawn blob's release: %v", err)
	}
	before := h.eventTotal(t)

	for i := range 2 {
		added, removed, err := h.store.ReplacePlacements(ctx, remotePeer, all, onlyA)
		if err != nil {
			t.Fatal(err)
		}
		if added != 0 || removed != 0 {
			t.Fatalf("repeat %d = +%d -%d, want +0 -0", i, added, removed)
		}
	}
	if n := h.eventTotal(t); n != before {
		t.Fatalf("events after repeating the answer = %d, want %d", n, before)
	}
	var again string
	if err := h.db.Reader().QueryRow(`SELECT released_at FROM blob_releases WHERE blob_hash = ?`, b).Scan(&again); err != nil {
		t.Fatal(err)
	}
	if again != releasedAt {
		t.Fatalf("release restamped by a repeat: %s, was %s", again, releasedAt)
	}
	taken, err := h.store.TakenPlacements(ctx, remotePeer, all)
	if err != nil {
		t.Fatal(err)
	}
	if !equalStrings(hashesOf(taken), []string{a}) {
		t.Fatalf("taken = %v, want [%s]", hashesOf(taken), a)
	}
}

// 🔴 A withdrawal of many placements in one exchange emits its events in
// ascending hash order, the order the source offers them in, every run: the
// event log of an exchange is reproducible, not a map's iteration order.
func TestAWithdrawalEmitsItsEventsInHashOrder(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.seedRemotePeer(t)
	// Offered, and so taken, in a scrambled order; withdrawn all at once.
	var take []placementwire.Entry
	var want []string
	for _, c := range []byte("7c3a9e1f5b") {
		take = append(take, placementwire.Entry{BlobHash: hashOf(c), Size: 1024, Held: true})
		want = append(want, hashOf(c))
	}
	sort.Strings(want)
	if _, _, err := h.store.ReplacePlacements(ctx, remotePeer, all, take); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := h.store.ReplacePlacements(ctx, remotePeer, all, nil); err != nil || removed != len(want) {
		t.Fatalf("withdraw: removed %d, %v; want %d", removed, err, len(want))
	}
	evs, err := h.events.Since(ctx, 0, []string{events.TypeBlobReleased}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(evs))
	for _, ev := range evs {
		got = append(got, ev.SubjectID)
	}
	if !equalStrings(got, want) {
		t.Fatalf("blob.released order = %v, want ascending hash order %v", got, want)
	}
}
