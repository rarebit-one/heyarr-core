package peerapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/peer/mtls"
	"github.com/rarebit-one/heyarr-core/internal/api/peerapi"
	"github.com/rarebit-one/heyarr-core/internal/personalstate/protocol"
)

// stubState is an in-memory StateStore for the route's own behaviour. It holds
// OPAQUE changes and never decrypts one — exactly what the peer surface is
// allowed to do. (It cannot import the encryption or CRDT packages any more than
// the surface can: the depguard boundary applies to this _test file too, which is
// why the "ciphertext" here is an opaque byte slice, not real AEAD output — the
// route's job is to move bytes verbatim, and the boundary test proves it has no
// path to read them.)
type stubState struct {
	changes   map[string][]protocol.EncryptedChange
	unknown   map[string]bool
	got       []protocol.EncryptedChange
	gotSpaces map[string]string         // space id -> kind
	gotKeys   map[string]string         // space id -> recipient (last)
	gotEpoch  map[string]int            // space id -> epoch of the last wrapped key
	epochs    map[string]int            // space id -> the key epoch this stub holds
	history   map[string]map[int]string // space id -> epoch -> sealed row
	badKind   string                    // a kind PutSpace rejects as invalid

	snapshots map[string]protocol.EncryptedSnapshot // space id -> latest snapshot
	gotSnap   *protocol.EncryptedSnapshot           // the last snapshot PutSnapshot accepted

	bases   map[string]protocol.EncryptedSnapshot // space id -> pinned base
	pinErr  error                                 // what PinBase answers, when set
	gotPin  string                                // the last snapshot id PinBase accepted
	askedOf []string                              // the ids the last HeldChanges was asked
}

func (s *stubState) HeadsFor(_ context.Context, spaceID string) ([]string, error) {
	if s.unknown[spaceID] {
		return nil, peerapi.ErrNoSuchSpace
	}
	return protocol.Heads(s.changes[spaceID]), nil
}

func (s *stubState) ChangesFor(_ context.Context, spaceID string) ([]protocol.EncryptedChange, error) {
	if s.unknown[spaceID] {
		return nil, peerapi.ErrNoSuchSpace
	}
	return s.changes[spaceID], nil
}

func (s *stubState) PutChange(_ context.Context, ch protocol.EncryptedChange) error {
	if s.unknown[ch.SpaceID] {
		return peerapi.ErrNoSuchSpace
	}
	if err := ch.Validate(); err != nil {
		return err
	}
	s.got = append(s.got, ch)
	return nil
}

func (s *stubState) PutSpace(_ context.Context, spaceID, kind string) error {
	if s.badKind != "" && kind == s.badKind {
		return peerapi.ErrInvalidState
	}
	if s.gotSpaces == nil {
		s.gotSpaces = map[string]string{}
	}
	s.gotSpaces[spaceID] = kind
	return nil
}

func (s *stubState) PutWrappedKey(_ context.Context, spaceID, recipient string, wrapped []byte, epoch int) error {
	if s.unknown[spaceID] {
		return peerapi.ErrNoSuchSpace
	}
	if recipient == "" || len(wrapped) == 0 {
		return peerapi.ErrInvalidState
	}
	switch current := s.epochs[spaceID]; {
	case epoch < current:
		return peerapi.ErrKeySuperseded
	case epoch > current:
		return peerapi.ErrKeyEpochAhead
	}
	if s.gotKeys == nil {
		s.gotKeys, s.gotEpoch = map[string]string{}, map[string]int{}
	}
	s.gotKeys[spaceID] = recipient
	s.gotEpoch[spaceID] = epoch
	return nil
}

func (s *stubState) PutKeyHistory(_ context.Context, spaceID string, epoch int, sealedPrev []byte) error {
	if s.unknown[spaceID] {
		return peerapi.ErrNoSuchSpace
	}
	if epoch < 1 || len(sealedPrev) == 0 {
		return peerapi.ErrInvalidState
	}
	if s.history == nil {
		s.history = map[string]map[int]string{}
	}
	if s.history[spaceID] == nil {
		s.history[spaceID] = map[int]string{}
	}
	if held, ok := s.history[spaceID][epoch]; ok {
		if held != string(sealedPrev) {
			return peerapi.ErrKeyHistoryFork
		}
		return nil
	}
	s.history[spaceID][epoch] = string(sealedPrev)
	if s.epochs == nil {
		s.epochs = map[string]int{}
	}
	if epoch > s.epochs[spaceID] {
		s.epochs[spaceID] = epoch
	}
	return nil
}

func (s *stubState) LatestSnapshotFor(_ context.Context, spaceID string) (protocol.EncryptedSnapshot, bool, error) {
	if s.unknown[spaceID] {
		return protocol.EncryptedSnapshot{}, false, peerapi.ErrNoSuchSpace
	}
	snap, ok := s.snapshots[spaceID]
	return snap, ok, nil
}

func (s *stubState) PutSnapshot(_ context.Context, snap protocol.EncryptedSnapshot) error {
	if s.unknown[snap.SpaceID] {
		return peerapi.ErrNoSuchSpace
	}
	if err := snap.Validate(); err != nil {
		return err
	}
	s.gotSnap = &snap
	return nil
}

func (s *stubState) HeldChanges(_ context.Context, spaceID string, ids []string) ([]string, error) {
	if s.unknown[spaceID] {
		return nil, peerapi.ErrNoSuchSpace
	}
	s.askedOf = ids
	have := map[string]bool{}
	for _, c := range s.changes[spaceID] {
		have[c.ChangeID] = true
	}
	var out []string
	for _, id := range ids {
		if have[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *stubState) Base(_ context.Context, spaceID string) (protocol.EncryptedSnapshot, bool, error) {
	if s.unknown[spaceID] {
		return protocol.EncryptedSnapshot{}, false, peerapi.ErrNoSuchSpace
	}
	b, ok := s.bases[spaceID]
	return b, ok, nil
}

func (s *stubState) PinBase(_ context.Context, spaceID, snapshotID string) (bool, error) {
	if s.unknown[spaceID] {
		return false, peerapi.ErrNoSuchSpace
	}
	if s.pinErr != nil {
		return false, s.pinErr
	}
	s.gotPin = snapshotID
	return true, nil
}

// serveState constructs a peer surface with a State backend, mirroring
// serveLeases.
func serveState(t *testing.T, self *peerNode, members mtls.Membership, src peerapi.StateStore) *listener {
	t.Helper()
	logs := &syncBuffer{}
	srv, err := peerapi.New(peerapi.Options{
		Addr:       "127.0.0.1:0",
		Material:   self.material,
		Members:    members,
		SelfPeerID: self.peerID,
		State:      src,
		Logger:     slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return &listener{srv: srv, self: self, addr: srv.Addr(), logs: logs}
}

func stateURL(l *listener, space, suffix string) string {
	return "https://" + l.addr + peerapi.Prefix + "/state/" + space + suffix
}

// mustChange mints an opaque change for a space, over the given parents.
func mustChange(t *testing.T, space string, parents []string, ciphertext []byte) protocol.EncryptedChange {
	t.Helper()
	ch, err := protocol.NewChange(space, parents, ciphertext)
	if err != nil {
		t.Fatalf("minting a change: %v", err)
	}
	return ch
}

// TestStateRouteServesOpaqueChangesToAMember: a member offers its heads and pulls
// the changes it is missing, as ciphertext moved verbatim, and pushes a new one.
func TestStateRouteServesOpaqueChangesToAMember(t *testing.T) {
	t.Parallel()
	const space = "0199aaaa-0000-7000-8000-00000000cafe"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	opaque := []byte("OPAQUE-CIPHERTEXT-not-a-playlist-name")
	chA := mustChange(t, space, nil, opaque)
	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: {chA}}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	// Heads.
	status, body, _, err := peerGet(t, client, stateURL(l, space, "/heads"))
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET heads: status=%d err=%v\n%s", status, err, body)
	}
	var heads struct {
		Heads []string `json:"heads"`
	}
	if err := json.Unmarshal([]byte(body), &heads); err != nil {
		t.Fatal(err)
	}
	if len(heads.Heads) != 1 || heads.Heads[0] != chA.ChangeID {
		t.Fatalf("heads = %v, want [%s]", heads.Heads, chA.ChangeID)
	}

	// Changes, served verbatim as ciphertext.
	status, body, _, err = peerGet(t, client, stateURL(l, space, "/changes"))
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET changes: status=%d err=%v\n%s", status, err, body)
	}
	var served struct {
		Changes []protocol.EncryptedChange `json:"changes"`
	}
	if err := json.Unmarshal([]byte(body), &served); err != nil {
		t.Fatal(err)
	}
	if len(served.Changes) != 1 {
		t.Fatalf("served %d changes, want 1", len(served.Changes))
	}
	if !bytes.Equal(served.Changes[0].Ciphertext, opaque) {
		t.Fatalf("the peer altered the change bytes in transit: got %q", served.Changes[0].Ciphertext)
	}

	// Push a new change; the peer accepts it after verifying its id.
	chB := mustChange(t, space, []string{chA.ChangeID}, []byte("OPAQUE-CIPHERTEXT-second"))
	payload, err := json.Marshal(chB)
	if err != nil {
		t.Fatal(err)
	}
	status, body, _, err = peerSend(t, client, http.MethodPost, stateURL(l, space, "/changes"), string(payload))
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST change: status=%d err=%v\n%s", status, err, body)
	}
	if len(st.got) != 1 || st.got[0].ChangeID != chB.ChangeID {
		t.Fatalf("peer did not store the pushed change: %+v", st.got)
	}
}

// mustSnapshot mints an opaque snapshot for a space at a frontier.
func mustSnapshot(t *testing.T, space string, frontier []string, ciphertext []byte) protocol.EncryptedSnapshot {
	t.Helper()
	snap, err := protocol.NewSnapshot(space, frontier, ciphertext)
	if err != nil {
		t.Fatalf("minting a snapshot: %v", err)
	}
	return snap
}

// TestStateSnapshotRouteOffersAndAcceptsOpaqueSnapshots: a member pulls the latest
// snapshot a peer holds (ciphertext moved verbatim) and pushes one, which the peer
// accepts after verifying its content-address — the snapshot leg of §44.
func TestStateSnapshotRouteOffersAndAcceptsOpaqueSnapshots(t *testing.T) {
	t.Parallel()
	const space = "0199dddd-0000-7000-8000-00000000face"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	opaque := []byte("OPAQUE-SNAPSHOT-not-a-playlist")
	held := mustSnapshot(t, space, nil, opaque)
	st := &stubState{
		changes:   map[string][]protocol.EncryptedChange{space: nil},
		snapshots: map[string]protocol.EncryptedSnapshot{space: held},
	}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	// Offer: the latest snapshot, served verbatim as ciphertext.
	status, body, _, err := peerGet(t, client, stateURL(l, space, "/snapshot"))
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET snapshot: status=%d err=%v\n%s", status, err, body)
	}
	var served protocol.EncryptedSnapshot
	if err := json.Unmarshal([]byte(body), &served); err != nil {
		t.Fatal(err)
	}
	if served.SnapshotID != held.SnapshotID || !bytes.Equal(served.Ciphertext, opaque) {
		t.Fatalf("the peer altered the snapshot in transit: %+v", served)
	}

	// Push a fresh snapshot; the peer accepts it after verifying its id.
	next := mustSnapshot(t, space, nil, []byte("OPAQUE-SNAPSHOT-second"))
	payload, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	status, body, _, err = peerSend(t, client, http.MethodPost, stateURL(l, space, "/snapshots"), string(payload))
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST snapshot: status=%d err=%v\n%s", status, err, body)
	}
	if st.gotSnap == nil || st.gotSnap.SnapshotID != next.SnapshotID {
		t.Fatalf("peer did not store the pushed snapshot: %+v", st.gotSnap)
	}
}

// TestStateLatestSnapshotAbsentIs404: a space with no snapshot yet 404s, distinct
// from a served empty body — the caller then seeds from the change log alone.
func TestStateLatestSnapshotAbsentIs404(t *testing.T) {
	t.Parallel()
	const space = "0199eeee-0000-7000-8000-00000000beef"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	status, _, _, err := peerGet(t, client, stateURL(l, space, "/snapshot"))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("GET snapshot on a space with none: status=%d, want 404", status)
	}
}

// TestStateSnapshotPushRejectsForgedID: a snapshot whose stated id does not match
// its bytes is refused before storage (Invariant 1), exactly as a change is.
func TestStateSnapshotPushRejectsForgedID(t *testing.T) {
	t.Parallel()
	const space = "0199ffff-0000-7000-8000-00000000d00d"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	forged := mustSnapshot(t, space, nil, []byte("OPAQUE-SNAPSHOT"))
	forged.SnapshotID = "blake3:0000000000000000000000000000000000000000000000000000000000000000" // a plausible but wrong id
	payload, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/snapshots"), string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("POST forged snapshot: status=%d, want 400", status)
	}
	if st.gotSnap != nil {
		t.Fatalf("the peer stored a forged snapshot: %+v", st.gotSnap)
	}
}

// TestStateSnapshotPushAcceptsMoreThanAChangeBody: a sibling replicating a
// snapshot a device could push must be able to store it, so the peer route shares
// the device route's protocol.MaxSnapshotBody instead of a change's 1 MiB.
//
// SABOTAGE: bound handleStateSnapshotPush by maxStateMetaBody (1 MiB) again, and the
// push below is refused.
func TestStateSnapshotPushAcceptsMoreThanAChangeBody(t *testing.T) {
	t.Parallel()
	const space = "0199ffff-0000-7000-8000-00000000b16b"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	// Three times a change's 1 MiB bound.
	big := mustSnapshot(t, space, nil, bytes.Repeat([]byte{0x5A}, 3<<20))
	payload, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	status, body, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/snapshots"), string(payload))
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST a %d-byte snapshot: status=%d err=%v\n%.200s", len(payload), status, err, body)
	}
	if st.gotSnap == nil || st.gotSnap.SnapshotID != big.SnapshotID {
		t.Fatalf("peer did not store the large snapshot")
	}
}

// wideMerge mints a change whose parents are n distinct synthetic change ids: the
// shape of a merge over a wide DAG, where the parents list, not the ciphertext,
// is the bulk of the body (#1009).
func wideMerge(t *testing.T, space string, n int) protocol.EncryptedChange {
	t.Helper()
	parents := make([]string, n)
	for i := range parents {
		parents[i] = fmt.Sprintf("blake3:%064x", i)
	}
	return mustChange(t, space, parents, []byte("OPAQUE-MERGE"))
}

// TestStateChangePushAcceptsWhatADeviceCanPush: a sibling replicating a change a
// device could push must be able to store it, so the peer route shares the device
// route's protocol.MaxChangeBody (#1009). The change below is shaped like the one
// that stalled a space for weeks: a merge naming about 45,000 parents, over 3 MiB
// of JSON, with a few bytes of ciphertext.
//
// SABOTAGE: bound handleStateChangePush by maxStateMetaBody (1 MiB) again, and the
// push below is refused.
func TestStateChangePushAcceptsWhatADeviceCanPush(t *testing.T) {
	t.Parallel()
	const space = "0199ffff-0000-7000-8000-00000000c4a1"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	merge := wideMerge(t, space, 45_000)
	payload, err := json.Marshal(merge)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= 3<<20 || len(payload) > protocol.MaxChangeBody {
		t.Fatalf("the merge is %d bytes; the test wants one over 3 MiB and within MaxChangeBody", len(payload))
	}
	status, body, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/changes"), string(payload))
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST a %d-byte change: status=%d err=%v\n%.200s", len(payload), status, err, body)
	}
	if len(st.got) != 1 || st.got[0].ChangeID != merge.ChangeID {
		t.Fatalf("the peer did not store the wide merge (stored %d changes)", len(st.got))
	}
}

// TestStateChangePushSaysAnOversizedChangeIsTooLarge: a change over the bound is
// refused naming its size, not with the decode error a truncated body gives
// ("unexpected EOF"), which said nothing an operator could act on (#1009).
func TestStateChangePushSaysAnOversizedChangeIsTooLarge(t *testing.T) {
	t.Parallel()
	const space = "0199ffff-0000-7000-8000-00000000c4a2"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	payload, err := json.Marshal(wideMerge(t, space, 60_000))
	if err != nil {
		t.Fatal(err)
	}
	if len(payload) <= protocol.MaxChangeBody {
		t.Fatalf("the merge is %d bytes; the test wants one over MaxChangeBody", len(payload))
	}
	status, body, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/changes"), string(payload))
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusBadRequest || !strings.Contains(body, "larger than") {
		t.Fatalf("POST an oversized change: status=%d, want 400 naming the size\n%.300s", status, body)
	}
	if len(st.got) != 0 {
		t.Fatal("the peer stored an oversized change")
	}
}

// TestStateChangesMissingFiltersByHave: offering a head suppresses the changes it
// already covers — the incremental pull (protocol.Missing), computed without
// decryption.
func TestStateChangesMissingFiltersByHave(t *testing.T) {
	t.Parallel()
	const space = "0199bbbb-0000-7000-8000-00000000beef"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	chA := mustChange(t, space, nil, []byte("OPAQUE-A"))
	chB := mustChange(t, space, []string{chA.ChangeID}, []byte("OPAQUE-B"))
	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: {chA, chB}}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	// have=chB → the caller holds B and (transitively) A → nothing missing.
	status, body, _, err := peerGet(t, client, stateURL(l, space, "/changes?have="+chB.ChangeID))
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET changes?have=B: status=%d err=%v", status, err)
	}
	var caughtUp struct {
		Changes []protocol.EncryptedChange `json:"changes"`
	}
	if err := json.Unmarshal([]byte(body), &caughtUp); err != nil {
		t.Fatal(err)
	}
	if len(caughtUp.Changes) != 0 {
		t.Fatalf("a caller holding the head should be missing nothing, got %d", len(caughtUp.Changes))
	}

	// have=chA → the caller holds A but not B → B is missing.
	status, body, _, err = peerGet(t, client, stateURL(l, space, "/changes?have="+chA.ChangeID))
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET changes?have=A: status=%d err=%v", status, err)
	}
	var behind struct {
		Changes []protocol.EncryptedChange `json:"changes"`
	}
	if err := json.Unmarshal([]byte(body), &behind); err != nil {
		t.Fatal(err)
	}
	if len(behind.Changes) != 1 || behind.Changes[0].ChangeID != chB.ChangeID {
		t.Fatalf("a caller holding only A should be missing exactly B, got %+v", behind.Changes)
	}
}

// TestStatePushRejectsForgedID: a change whose stated id does not match its bytes
// is a 400, refused before storage (Invariant 1).
func TestStatePushRejectsForgedID(t *testing.T) {
	t.Parallel()
	const space = "0199cccc-0000-7000-8000-00000000d00d"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)

	forged := protocol.EncryptedChange{
		SpaceID:    space,
		ChangeID:   "blake3:deadbeef",
		Ciphertext: []byte("OPAQUE-but-the-id-is-a-lie-and-long-enough"),
	}
	payload, err := json.Marshal(forged)
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := peerSend(t, dialler(t, b, root), http.MethodPost, stateURL(l, space, "/changes"), string(payload))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("a forged change id should be a 400, got %d", status)
	}
	if len(st.got) != 0 {
		t.Fatal("a forged change reached the store — it must be refused before storage")
	}
}

// TestStateAnswers503WithNoBackend: a node with no personal-state store still
// MOUNTS the routes (so the OpenAPI parity walk sees them) and answers 503.
func TestStateAnswers503WithNoBackend(t *testing.T) {
	t.Parallel()
	const space = "0199dddd-0000-7000-8000-00000000face"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	l := serve(t, a, root) // no State backend wired

	status, _, _, err := peerGet(t, dialler(t, b, root), stateURL(l, space, "/heads"))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if status != http.StatusServiceUnavailable {
		t.Fatalf("a node that keeps no personal state should answer 503, got %d", status)
	}
}

// TestStateUnknownSpaceIs404: a space this peer has not been replicated is a 404,
// not a 500 — the not-found the wiring adapter translates.
func TestStateUnknownSpaceIs404(t *testing.T) {
	t.Parallel()
	const space = "0199eeee-0000-7000-8000-000000001234"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	st := &stubState{unknown: map[string]bool{space: true}}
	l := serveState(t, a, root, st)

	status, _, _, err := peerGet(t, dialler(t, b, root), stateURL(l, space, "/changes"))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if status != http.StatusNotFound {
		t.Fatalf("an unknown space should be a 404, got %d", status)
	}
}

// TestANonMemberCannotReachState: a stranger is refused at the mTLS handshake, so
// the state routes are unreachable to a non-member — like every peer route.
func TestANonMemberCannotReachState(t *testing.T) {
	t.Parallel()
	const space = "0199ffff-0000-7000-8000-000000005678"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	stranger := newPeerNode(t, "stranger-id", "stranger")
	root := newTrustRoot(a.member()) // stranger is NOT enrolled
	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)

	if _, _, _, err := peerGet(t, dialler(t, stranger, root), stateURL(l, space, "/heads")); err == nil {
		t.Fatal("a non-member reached the state route; the mTLS handshake should have refused it")
	}
}

// TestStatePutSpaceAndWrappedKey: a sibling replicates a space's identity and a
// wrapped key to this peer over the metadata routes; both are stored (204), and a
// malformed push (bad kind, empty recipient) is a 400.
func TestStatePutSpaceAndWrappedKey(t *testing.T) {
	t.Parallel()
	const space = "0199a0a0-0000-7000-8000-0000000000aa"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	st := &stubState{badKind: "nonsense"}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	// Replicate the space.
	status, body, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, ""), `{"kind":"personal"}`)
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("POST space: status=%d err=%v body=%s", status, err, body)
	}
	if st.gotSpaces[space] != "personal" {
		t.Fatalf("the space was not recorded: %+v", st.gotSpaces)
	}

	// A bad kind is a 400.
	status, _, _, err = peerSend(t, client, http.MethodPost, stateURL(l, space, ""), `{"kind":"nonsense"}`)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("a bad kind should be a 400, got %d", status)
	}

	// Replicate a wrapped key.
	keyBody := `{"recipient":"x25519:` + repeatHexTest("cc", 32) + `","wrapped":"` + base64Std("OPAQUE-WRAP") + `"}`
	status, body, _, err = peerSend(t, client, http.MethodPost, stateURL(l, space, "/keys"), keyBody)
	if err != nil || status != http.StatusNoContent {
		t.Fatalf("POST wrapped key: status=%d err=%v body=%s", status, err, body)
	}
	if st.gotKeys[space] == "" {
		t.Fatalf("the wrapped key was not recorded: %+v", st.gotKeys)
	}

	// An empty recipient is a 400.
	status, _, _, err = peerSend(t, client, http.MethodPost, stateURL(l, space, "/keys"), `{"recipient":"","wrapped":"AA=="}`)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("an empty recipient should be a 400, got %d", status)
	}
}

func repeatHexTest(unit string, n int) string {
	out := ""
	for len(out) < n*2 {
		out += unit
	}
	return out[:n*2]
}

func base64Std(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// TestStateKeyEpochRoutes (ADR-0103): a sibling replicates a key-history row and
// then a wrap at its epoch; a re-push of the same row is a 204, a forked one a
// 409. A wrap at a superseded epoch is a 409 carrying key_epoch_superseded — the
// code the replicator skips on — and one at an unreached epoch a 409 carrying
// key_epoch_ahead.
func TestStateKeyEpochRoutes(t *testing.T) {
	t.Parallel()
	const space = "0199a0a0-0000-7000-8000-0000000000bb"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	st := &stubState{unknown: map[string]bool{"0199a0a0-0000-7000-8000-0000000000ff": true}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)
	recip := "x25519:" + repeatHexTest("cc", 32)
	wrapBody := func(epoch string) string {
		body := `{"recipient":"` + recip + `","wrapped":"` + base64Std("OPAQUE-WRAP") + `"`
		if epoch != "" {
			body += `,"epoch":` + epoch
		}
		return body + "}"
	}

	steps := []struct {
		name     string
		space    string
		suffix   string
		body     string
		want     int
		wantCode string
	}{
		{name: "a wrap with no epoch is epoch 0", suffix: "/keys", body: wrapBody(""), want: http.StatusNoContent},
		{name: "a wrap ahead of the history", suffix: "/keys", body: wrapBody("1"), want: http.StatusConflict, wantCode: peerapi.CodeKeyEpochAhead},
		{name: "the history row", suffix: "/key-history", body: `{"epoch":1,"sealed_prev":"` + base64Std("K0-UNDER-K1") + `"}`, want: http.StatusNoContent},
		{name: "the same row again", suffix: "/key-history", body: `{"epoch":1,"sealed_prev":"` + base64Std("K0-UNDER-K1") + `"}`, want: http.StatusNoContent},
		{name: "a forked row", suffix: "/key-history", body: `{"epoch":1,"sealed_prev":"` + base64Std("OTHER") + `"}`, want: http.StatusConflict, wantCode: peerapi.CodeKeyHistoryFork},
		{name: "a wrap at the new epoch", suffix: "/keys", body: wrapBody("1"), want: http.StatusNoContent},
		{name: "a superseded wrap", suffix: "/keys", body: wrapBody("0"), want: http.StatusConflict, wantCode: peerapi.CodeKeySuperseded},
		{name: "a superseded wrap with no epoch", suffix: "/keys", body: wrapBody(""), want: http.StatusConflict, wantCode: peerapi.CodeKeySuperseded},
		{name: "epoch 0 has no history row", suffix: "/key-history", body: `{"epoch":0,"sealed_prev":"AA=="}`, want: http.StatusBadRequest},
		{name: "an unknown field", suffix: "/key-history", body: `{"epoch":2,"sealed_prev":"AA==","key":"x"}`, want: http.StatusBadRequest},
		{name: "a space this peer does not hold", space: "0199a0a0-0000-7000-8000-0000000000ff", suffix: "/key-history", body: `{"epoch":1,"sealed_prev":"AA=="}`, want: http.StatusNotFound},
	}
	for _, step := range steps {
		sp := space
		if step.space != "" {
			sp = step.space
		}
		status, body, _, err := peerSend(t, client, http.MethodPost, stateURL(l, sp, step.suffix), step.body)
		if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if status != step.want {
			t.Fatalf("%s: status %d, want %d: %s", step.name, status, step.want, body)
		}
		if step.wantCode != "" {
			var doc struct {
				Code string `json:"code"`
			}
			if err := json.Unmarshal([]byte(body), &doc); err != nil || doc.Code != step.wantCode {
				t.Fatalf("%s: problem code %q (%v), want %q: %s", step.name, doc.Code, err, step.wantCode, body)
			}
		}
	}
	if st.gotEpoch[space] != 1 {
		t.Fatalf("the last accepted wrap was at epoch %d, want 1", st.gotEpoch[space])
	}
}

// TestStateHeldConfirmsIDsAndNamesTheBase: the audit route answers which offered
// ids this peer holds, in the order asked, and its pinned base (#681, #682).
func TestStateHeldConfirmsIDsAndNamesTheBase(t *testing.T) {
	t.Parallel()
	const space = "0199aaaa-0000-7000-8000-0000000000a1"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())

	chA := mustChange(t, space, nil, []byte("OPAQUE-A"))
	chB := mustChange(t, space, []string{chA.ChangeID}, []byte("OPAQUE-B"))
	base := mustSnapshot(t, space, []string{chA.ChangeID}, []byte("OPAQUE-BASE"))
	st := &stubState{
		changes: map[string][]protocol.EncryptedChange{space: {chA}},
		bases:   map[string]protocol.EncryptedSnapshot{space: base},
	}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	body := `{"change_ids":["` + chB.ChangeID + `","` + chA.ChangeID + `"]}`
	status, resp, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/held"), body)
	if err != nil || status != http.StatusOK {
		t.Fatalf("POST held: status=%d err=%v\n%s", status, err, resp)
	}
	var got struct {
		Held []string           `json:"held"`
		Base *peerapi.StateBase `json:"base"`
	}
	if err := json.Unmarshal([]byte(resp), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Held) != 1 || got.Held[0] != chA.ChangeID {
		t.Fatalf("held = %v, want only %s", got.Held, chA.ChangeID)
	}
	if got.Base == nil || got.Base.SnapshotID != base.SnapshotID || len(got.Base.Frontier) != 1 {
		t.Fatalf("base = %+v, want %s", got.Base, base.SnapshotID)
	}

	// An oversized query is refused rather than served.
	ids := make([]string, peerapi.MaxHeldQuery+1)
	for i := range ids {
		ids[i] = "x"
	}
	big, _ := json.Marshal(map[string][]string{"change_ids": ids})
	if status, _, _, _ := peerSend(t, client, http.MethodPost, stateURL(l, space, "/held"), string(big)); status != http.StatusBadRequest {
		t.Fatalf("an oversized held query: status=%d, want 400", status)
	}
}

// TestStatePinBaseRoute: a sibling pins its base; a pin that does not cover this
// peer's base is a 409 base_not_covering the sibling skips, and one naming a
// snapshot this peer does not hold is a 409 base_not_held.
func TestStatePinBaseRoute(t *testing.T) {
	t.Parallel()
	const space = "0199aaaa-0000-7000-8000-0000000000b2"
	a := newPeerNode(t, "peer-a-id", "peer-a")
	b := newPeerNode(t, "peer-b-id", "peer-b")
	root := newTrustRoot(a.member(), b.member())
	st := &stubState{changes: map[string][]protocol.EncryptedChange{space: nil}}
	l := serveState(t, a, root, st)
	client := dialler(t, b, root)

	status, resp, _, err := peerSend(t, client, http.MethodPost, stateURL(l, space, "/base"), `{"snapshot_id":"blake3:feed"}`)
	if err != nil || status != http.StatusOK || st.gotPin != "blake3:feed" {
		t.Fatalf("POST base: status=%d err=%v pin=%q\n%s", status, err, st.gotPin, resp)
	}
	for _, tc := range []struct {
		err  error
		code string
	}{{peerapi.ErrBaseNotCovering, peerapi.CodeBaseNotCovering}, {peerapi.ErrSnapshotNotHeld, peerapi.CodeSnapshotNotHeld}} {
		st.pinErr = tc.err
		status, resp, _, _ := peerSend(t, client, http.MethodPost, stateURL(l, space, "/base"), `{"snapshot_id":"blake3:feed"}`)
		if status != http.StatusConflict || !strings.Contains(resp, tc.code) {
			t.Fatalf("pin refused with %v: status=%d body=%s, want 409 %s", tc.err, status, resp, tc.code)
		}
	}
	if status, _, _, _ := peerSend(t, client, http.MethodPost, stateURL(l, space, "/base"), `{}`); status != http.StatusBadRequest {
		t.Fatalf("a pin naming no snapshot: status=%d, want 400", status)
	}
}
