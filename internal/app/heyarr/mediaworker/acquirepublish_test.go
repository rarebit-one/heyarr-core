package mediaworker

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rarebit-one/heyarr-core/internal/catalogop"
	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/providers"
)

const fakeInfohash = "0123456789abcdef0123456789abcdef01234567"

// recordingPublisher captures what the grab asked it to publish, and can be
// made to fail so the retry contract is observable.
type recordingPublisher struct {
	calls []string
	fail  error
}

func (p *recordingPublisher) Publish(_ context.Context, desiredItemID, candidateID string, transfer providers.Transfer) error {
	transferID := transfer.ID
	p.calls = append(p.calls, desiredItemID+"|"+candidateID+"|"+transferID)
	return p.fail
}

func (h *grabHarness) grabWith(t *testing.T, candidateID string, pub AcquirePublisher) error {
	t.Helper()
	payload, err := json.Marshal(acquisition.GrabPayload{DesiredItemID: h.want, CandidateID: candidateID})
	if err != nil {
		t.Fatal(err)
	}
	handler := GrabReleaseHandler(h.reg, h.cat, slog.New(slog.DiscardHandler), WithAcquirePublisher(pub))
	return handler(t.Context(), jobs.Job{Type: acquisition.GrabJobType, Payload: payload})
}

// TestAGrabPublishesTheChosenReleaseForSiblings: the grab hands the want and
// the client's transfer id to the publisher, once, and the want reaches QUEUED.
func TestAGrabPublishesTheChosenReleaseForSiblings(t *testing.T) {
	t.Parallel()
	h := newGrabHarness(t)
	h.fake.Offer("Arrival", offer("good", 2160, "hevc"))
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	pub := &recordingPublisher{}
	if err := h.grabWith(t, h.selectedID(t), pub); err != nil {
		t.Fatal(err)
	}
	if got := h.state(t).Name(); got != "QUEUED" {
		t.Fatalf("after a grab the want is %s, want QUEUED", got)
	}
	if len(pub.calls) != 1 || !strings.HasPrefix(pub.calls[0], h.want+"|") {
		t.Fatalf("publisher calls = %v, want one for %s", pub.calls, h.want)
	}
	// A re-run of the same job does not publish twice: the want is QUEUED and
	// the handler skips before it reaches the client.
	if err := h.grabWith(t, h.selectedID(t), pub); err != nil {
		t.Fatal(err)
	}
	if len(pub.calls) != 1 {
		t.Fatalf("a re-run published again: %v", pub.calls)
	}
}

// TestAFailedPublishLeavesTheWantSelectedAndRetries: publishing is between the
// row and the transition on purpose. If it fails the job errors (so it retries)
// and the want stays SELECTED; the retry publishes again and then advances.
func TestAFailedPublishLeavesTheWantSelectedAndRetries(t *testing.T) {
	t.Parallel()
	h := newGrabHarness(t)
	h.fake.Offer("Arrival", offer("good", 2160, "hevc"))
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	pub := &recordingPublisher{fail: errors.New("op store is away")}
	if err := h.grabWith(t, h.selectedID(t), pub); err == nil {
		t.Fatal("a failed publish did not fail the job")
	}
	if got := h.state(t).Name(); got != "SELECTED" {
		t.Fatalf("after a failed publish the want is %s, want SELECTED", got)
	}
	pub.fail = nil
	if err := h.grabWith(t, h.selectedID(t), pub); err != nil {
		t.Fatal(err)
	}
	if got := h.state(t).Name(); got != "QUEUED" {
		t.Fatalf("after the retry the want is %s, want QUEUED", got)
	}
	if len(pub.calls) != 2 {
		t.Fatalf("publisher calls = %v, want 2", pub.calls)
	}
}

// fakeFacts and fakeOps stand in for the catalog and the op-log store.
type fakeFacts struct {
	facts catalog.AcquireFacts
	err   error
}

func (f fakeFacts) AcquireFacts(context.Context, string) (catalog.AcquireFacts, error) {
	return f.facts, f.err
}

type fakeOps struct {
	heads    []string
	recorded []string
}

func (o *fakeOps) Heads(context.Context) ([]string, error) { return o.heads, nil }
func (o *fakeOps) RecordOps(_ context.Context, ops []string) error {
	o.recorded = append(o.recorded, ops...)
	return nil
}

func newPublisher(t *testing.T, facts catalog.AcquireFacts) (*CatalogAcquirePublisher, *fakeOps) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	ops := &fakeOps{heads: []string{"sha256:" + strings.Repeat("ab", 32)}}
	return &CatalogAcquirePublisher{
		Facts:  fakeFacts{facts: facts},
		Ops:    ops,
		Signer: priv,
		Site:   "north",
		Now:    func() time.Time { return time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC) },
	}, ops
}

var arrivalSelectedAt = time.Date(2026, 10, 19, 22, 15, 0, 0, time.UTC)

func arrivalFacts() catalog.AcquireFacts {
	return catalog.AcquireFacts{
		SelectedAt:     arrivalSelectedAt,
		ContentType:    "movie",
		WorkKey:        "movie:arrival:2016",
		WorkTitle:      "Arrival",
		Year:           2016,
		Scope:          catalogop.ScopeWork,
		Aspect:         catalogop.AspectPrimary,
		Profile:        "living-room",
		CandidateID:    "infohash:" + fakeInfohash,
		CandidateTitle: "Arrival 2016 2160p",
		Size:           12_000_000_000,
	}
}

// TestThePublishedOpCarriesTheFactsAndNothingSecret: the op a sibling will
// read names the work, the scope, the profile and the infohash; it carries no
// trackers (so no passkey can leak) and is signed by this peer.
func TestThePublishedOpCarriesTheFactsAndNothingSecret(t *testing.T) {
	t.Parallel()
	pub, ops := newPublisher(t, arrivalFacts())
	// The client reports the hash upper-case; the op pins it lower-case.
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: strings.ToUpper(fakeInfohash)}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 1 {
		t.Fatalf("recorded %d ops, want 1", len(ops.recorded))
	}
	op, err := catalogop.Verify(ops.recorded[0])
	if err != nil {
		t.Fatalf("the published op does not verify: %v", err)
	}
	if op.Kind != catalogop.OpAcquire || op.Acquire == nil {
		t.Fatalf("kind = %s", op.Kind)
	}
	a := op.Acquire
	if op.Target.ContentType != "movie" || op.Target.WorkKey != "movie:arrival:2016" {
		t.Errorf("target = %+v", op.Target)
	}
	if a.Infohash != fakeInfohash || a.Profile != "living-room" || a.Scope != catalogop.ScopeWork ||
		a.Aspect != catalogop.AspectPrimary || a.WorkTitle != "Arrival" || a.Year != 2016 ||
		a.Title != "Arrival 2016 2160p" || a.Size != 12_000_000_000 || a.Site != "north" || a.Private {
		t.Errorf("acquire body = %+v", a)
	}
	if len(a.Trackers) != 0 {
		t.Errorf("trackers published: %v", a.Trackers)
	}
	if len(op.Prev) != 1 || op.Prev[0] != ops.heads[0] {
		t.Errorf("prev = %v, want the store's heads", op.Prev)
	}
	// The op's selected-at is the persisted selection time, not the
	// publisher's clock, so a re-publish after a crash ranks the same.
	if !a.SelectedAt.Equal(arrivalSelectedAt) {
		t.Errorf("selected-at = %v, want the persisted %v", a.SelectedAt, arrivalSelectedAt)
	}
	pub2, ops2 := newPublisher(t, arrivalFacts())
	pub2.Now = func() time.Time { return time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC) }
	if err := pub2.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	op2, err := catalogop.Verify(ops2.recorded[0])
	if err != nil {
		t.Fatal(err)
	}
	if !op2.Acquire.SelectedAt.Equal(arrivalSelectedAt) {
		t.Errorf("a later re-publish moved selected-at to %v", op2.Acquire.SelectedAt)
	}
}

// TestAPrivateIndexersReleaseIsPublishedPrivate: provenance travels, so the
// sibling resolves it through its own indexer rather than a public swarm.
func TestAPrivateIndexersReleaseIsPublishedPrivate(t *testing.T) {
	t.Parallel()
	f := arrivalFacts()
	f.Private = true
	pub, ops := newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", f.CandidateID, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	op, err := catalogop.Verify(ops.recorded[0])
	if err != nil {
		t.Fatal(err)
	}
	if !op.Acquire.Private || len(op.Acquire.Trackers) != 0 {
		t.Errorf("private release published as %+v", op.Acquire)
	}
}

// TestNonTorrentTransfersAreNotPublished: an HTTP enclosure or a usenet
// article has no infohash, so there is nothing a sibling could join.
func TestNonTorrentTransfersAreNotPublished(t *testing.T) {
	t.Parallel()
	pub, ops := newPublisher(t, arrivalFacts())
	for _, id := range []string{"fake:1", "http-7", "", "nzb-abc"} {
		if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: id}); err != nil {
			t.Fatalf("transfer %q: %v", id, err)
		}
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops for non-torrent transfers", len(ops.recorded))
	}
}

// TestAClientThatTookADifferentReleaseIsNotPublished: when the selected
// candidate's id is an infohash and the client's transfer hash disagrees, the
// publisher refuses rather than telling siblings to fetch bytes this site did
// not choose.
func TestAClientThatTookADifferentReleaseIsNotPublished(t *testing.T) {
	t.Parallel()
	pub, ops := newPublisher(t, arrivalFacts())
	other := strings.Repeat("f", 40)
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: other}); err == nil {
		t.Fatal("a mismatched infohash was published")
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops despite the mismatch", len(ops.recorded))
	}
	// A candidate id that is NOT an infohash (a hashed guid) cannot disagree,
	// so the client's hash is taken as the identity.
	f := arrivalFacts()
	f.CandidateID = "sha256:" + strings.Repeat("0", 64)
	pub, ops = newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", f.CandidateID, providers.Transfer{ID: other}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 1 {
		t.Fatalf("recorded %d ops, want 1", len(ops.recorded))
	}
}

// TestNoSelectionPublishesNothing: a want whose selection went away between
// the grab and now has nothing to tell a sibling, and that is not an error.
func TestNoSelectionPublishesNothing(t *testing.T) {
	t.Parallel()
	pub, ops := newPublisher(t, catalog.AcquireFacts{})
	pub.Facts = fakeFacts{err: catalog.ErrNoSelection}
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops with no selection", len(ops.recorded))
	}
}

// TestANilPublisherIsSafe: a node without a signer publishes nothing and the
// grab is unaffected.
func TestANilPublisherIsSafe(t *testing.T) {
	t.Parallel()
	var pub *CatalogAcquirePublisher
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
}

// TestOversizedDisplayFieldsAreClippedNotRefused: a release title longer than
// the op allows must not wedge the grab (the client already has the
// transfer); it is clipped on a rune boundary and the op still signs.
func TestOversizedDisplayFieldsAreClippedNotRefused(t *testing.T) {
	t.Parallel()
	f := arrivalFacts()
	f.CandidateTitle = strings.Repeat("é", catalogop.MaxTitle) // 2 bytes each: twice the limit
	f.WorkTitle = strings.Repeat("x", catalogop.MaxTitle+40)
	pub, ops := newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", f.CandidateID, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatalf("an oversized title refused the publish: %v", err)
	}
	op, err := catalogop.Verify(ops.recorded[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(op.Acquire.Title) > catalogop.MaxTitle || !utf8.ValidString(op.Acquire.Title) {
		t.Errorf("title clipped to %d bytes, valid=%v", len(op.Acquire.Title), utf8.ValidString(op.Acquire.Title))
	}
	if len(op.Acquire.WorkTitle) != catalogop.MaxTitle {
		t.Errorf("work title clipped to %d bytes, want %d", len(op.Acquire.WorkTitle), catalogop.MaxTitle)
	}
}

// TestASelectionThatChangedUnderTheGrabIsNotPublished: a by-hand override that
// lands between the grab's SelectedSource and the publish swaps the selected
// row; the facts no longer describe the grabbed release, so nothing is
// published (the override's own grab publishes its own op).
func TestASelectionThatChangedUnderTheGrabIsNotPublished(t *testing.T) {
	t.Parallel()
	f := arrivalFacts()
	f.CandidateID = "sha256:" + strings.Repeat("0", 64) // the overriding pick, a hashed guid
	pub, ops := newPublisher(t, f)
	err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash, providers.Transfer{ID: fakeInfohash})
	if !errors.Is(err, ErrSelectionChanged) {
		t.Fatalf("err = %v, want ErrSelectionChanged", err)
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops for a selection that changed under the grab", len(ops.recorded))
	}
}

// TestAWantNoOpCanExpressIsNotPublishedAndDoesNotRetry: an item key past the
// op's scope limit is a property of the want, so the publish records nothing
// and succeeds rather than failing the grab on every retry.
func TestAWantNoOpCanExpressIsNotPublishedAndDoesNotRetry(t *testing.T) {
	t.Parallel()
	f := arrivalFacts()
	f.Scope = catalogop.ScopeItemPrefix + strings.Repeat("k", catalogop.MaxScope)
	pub, ops := newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", f.CandidateID, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatalf("an inexpressible want failed the publish: %v", err)
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops for a want no op can express", len(ops.recorded))
	}
}

// TestAReleaseTakenFromASiblingIsNotRepublished: the grab of a fan-out
// release publishes nothing, so the op does not echo back to its origin.
func TestAReleaseTakenFromASiblingIsNotRepublished(t *testing.T) {
	t.Parallel()
	f := arrivalFacts()
	f.Provider = catalog.FanOutProviderPrefix + "north"
	pub, ops := newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", f.CandidateID, providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 0 {
		t.Fatalf("published %d ops for a release a sibling chose", len(ops.recorded))
	}
}

// TestAGrabWhoseSelectionChangedRetriesForTheCurrentOne: when the publisher
// reports the selection changed under the grab, the job neither advances (the
// want would be QUEUED on the old transfer) nor completes (the override's
// enqueue collapsed into this job, so nothing else would grab, #793): it
// fails, the want stays SELECTED, and the retry grabs and advances.
func TestAGrabWhoseSelectionChangedRetriesForTheCurrentOne(t *testing.T) {
	t.Parallel()
	h := newGrabHarness(t)
	h.fake.Offer("Arrival", offer("good", 2160, "hevc"))
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	pub := &recordingPublisher{fail: ErrSelectionChanged}
	err := h.grabWith(t, h.selectedID(t), pub)
	if !errors.Is(err, ErrSelectionChanged) {
		t.Fatalf("err = %v, want the job to fail with ErrSelectionChanged so it retries", err)
	}
	if got := h.state(t).Name(); got != "SELECTED" {
		t.Fatalf("after a changed selection the want is %s, want SELECTED", got)
	}

	if err := h.grabWith(t, h.selectedID(t), &recordingPublisher{}); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	if got := h.state(t).Name(); got != "QUEUED" {
		t.Fatalf("after the retry the want is %s, want QUEUED", got)
	}
}

// hookPublisher runs a hook in place of publishing: a test's way to land a
// by-hand override after the publish has read the selection.
type hookPublisher struct {
	hook func(ctx context.Context) error
}

func (p hookPublisher) Publish(ctx context.Context, _, _ string, _ providers.Transfer) error {
	return p.hook(ctx)
}

// TestAnOverrideAfterThePublishStopsTheGrabFromQueueingTheOldRelease: an
// override that commits after the publish but before SELECTED → QUEUED must
// not be overwritten by a QUEUED naming the old transfer. The guarded
// transition refuses, the job fails, and the retry grabs the override.
func TestAnOverrideAfterThePublishStopsTheGrabFromQueueingTheOldRelease(t *testing.T) {
	t.Parallel()
	h := newGrabHarness(t)
	h.fake.Offer("Arrival", offer("good", 2160, "hevc"), offer("plain", 1080, "h264"))
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	if got := h.selectedID(t); got != "good" {
		t.Fatalf("precondition: selected %s, want good", got)
	}
	override := hookPublisher{hook: func(ctx context.Context) error {
		_, err := h.cat.OverrideSelection(ctx, h.want, "plain")
		return err
	}}
	err := h.grabWith(t, "good", override)
	if !errors.Is(err, ErrSelectionChanged) {
		t.Fatalf("err = %v, want ErrSelectionChanged so the job retries", err)
	}
	if got := h.state(t).Name(); got != "SELECTED" {
		t.Fatalf("after the override the want is %s, want SELECTED", got)
	}

	if err := h.grabWith(t, "good", &recordingPublisher{}); err != nil {
		t.Fatalf("the retry failed: %v", err)
	}
	added := h.client.Added()
	if len(added) != 2 || !strings.Contains(string(added[1]), "btih:plain") {
		t.Fatalf("client was handed %v, want the override fetched on the retry", added)
	}
	if got := h.state(t).Name(); got != "QUEUED" {
		t.Fatalf("after the retry the want is %s, want QUEUED", got)
	}
}

// TestAPublicReleaseCarriesItsCredentialFreeTrackers: the op lists the
// client's announce URLs for a public release, so a sibling finds the swarm
// through its trackers rather than DHT alone, but only those that cannot hold
// a credential: no userinfo, query or fragment, and no path beyond /announce.
// A private release carries none.
func TestAPublicReleaseCarriesItsCredentialFreeTrackers(t *testing.T) {
	t.Parallel()
	announce := []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"udp://tracker.opentrackr.org:1337/announce", // reported twice
		"http://tracker.example.org/announce",
		"https://tracker.example.org:443/",
		"udp://open.example.net:6969",
		"https://user:secret@tracker.example.org/announce",                                // userinfo
		"https://tracker.example.org/announce?passkey=abc",                                // query
		"https://tracker.example.org/0123456789abcdef0123/announce",                       // a path passkey
		"magnet:?xt=urn:btih:" + fakeInfohash,                                             // not a tracker
		"ftp://tracker.example.org/announce",                                              // scheme
		"udp://" + strings.Repeat("x", catalogop.MaxTrackerLen) + ".example.org/announce", // too long
	}
	pub, ops := newPublisher(t, arrivalFacts())
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash,
		providers.Transfer{ID: fakeInfohash, Trackers: announce}); err != nil {
		t.Fatal(err)
	}
	op, err := catalogop.Verify(ops.recorded[0])
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"http://tracker.example.org/announce",
		"https://tracker.example.org:443/",
		"udp://open.example.net:6969",
	}
	if strings.Join(op.Acquire.Trackers, " ") != strings.Join(want, " ") {
		t.Fatalf("trackers = %v, want %v", op.Acquire.Trackers, want)
	}

	f := arrivalFacts()
	f.Private = true
	pub, ops = newPublisher(t, f)
	if err := pub.Publish(t.Context(), "want-1", "infohash:"+fakeInfohash,
		providers.Transfer{ID: fakeInfohash, Trackers: announce}); err != nil {
		t.Fatal(err)
	}
	op, err = catalogop.Verify(ops.recorded[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(op.Acquire.Trackers) != 0 {
		t.Fatalf("a private release published trackers: %v", op.Acquire.Trackers)
	}
}

func TestRecordingAcquisitionDoesNotPublishToOlderPeers(t *testing.T) {
	t.Parallel()
	facts := catalog.AcquireFacts{WorkKey: "music-recording:11111111-1111-4111-8111-111111111111", CandidateID: "good"}
	pub, ops := newPublisher(t, facts)
	if err := pub.Publish(context.Background(), "want", "good", providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 0 {
		t.Fatal("recording was published without peer capability")
	}
}

func TestComicIssueAcquisitionDoesNotPublishToOlderPeers(t *testing.T) {
	facts := catalog.AcquireFacts{WorkKey: "comic-issue:test", CandidateID: "good"}
	pub, ops := newPublisher(t, facts)
	if err := pub.Publish(context.Background(), "want", "good", providers.Transfer{ID: fakeInfohash}); err != nil {
		t.Fatal(err)
	}
	if len(ops.recorded) != 0 {
		t.Fatal("comic issue was published without peer capability")
	}
}
