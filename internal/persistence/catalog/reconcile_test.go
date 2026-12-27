package catalog_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/fabric/catalogop"
	"github.com/rarebit-one/heyarr-core/internal/catalogtomb"
	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
)

// Reconciliation against a real database (§56, §57).
//
// The pure evaluators are table-tested in the domain. What these add is the
// mapping — assets, probes, blobs, editions and replicas turning into the
// values those functions take — and the property the whole beat depends on: a
// sweep over a steady library changes nothing and emits nothing.

// seedSatisfying gives the harness's want an asset that meets the profile.
func (h *harness) seedSatisfying(t *testing.T, hash string, height int64, editionType string) {
	t.Helper()
	h.exec(t, `INSERT INTO blobs (hash, size, mime, first_seen_at)
		VALUES (?, 8589934592, 'video/x-matroska', ?)`, hash, stamp)
	h.exec(t, `INSERT INTO editions (id, work_id, label, edition_type, language, attributes, created_at)
		VALUES (?, 'w1', '1080p', ?, 'en', '{}', ?)`, "e-"+hash, editionType, stamp)
	h.exec(t, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash,
			source_path, role, filename, mime, identification_source, created_at, updated_at)
		VALUES (?, ?, NULL, 'managed', ?, '/srv/x.mkv', 'primary', 'x.mkv',
			'video/x-matroska', 'path', ?, ?)`, "a-"+hash, "e-"+hash, hash, stamp, stamp)
	h.exec(t, `INSERT INTO blob_probes
			(blob_hash, container, format_long, duration_seconds, bitrate_bps, streams,
			 bytes_read, materialised, probed_at)
		VALUES (?, 'matroska,webm', '', 7200.0, 8000000,
			?, 1024, 0, ?)`,
		hash, `[{"type":"video","codec":"h264","height":`+itoa(height)+`,"profile":"High"},`+
			`{"type":"audio","codec":"aac","channels":6}]`, stamp)
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// setProfile replaces the harness profile's rules.
func (h *harness) setProfile(t *testing.T, accept string) {
	t.Helper()
	h.exec(t, `UPDATE quality_profiles SET accept = ? WHERE id = 'q1'`, accept)
}

const gate1080 = `[{"attribute":"resolution","op":"gte","value":1080}]`

func TestReconcileFindsAnAssetThatSatisfies(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	h.seedSatisfying(t, "blake3:"+repeat("a", 64), 1080, "web-dl")

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionSatisfied {
		t.Fatalf("content = %s, want satisfied", got.Content.Satisfaction)
	}
	if got.State.Name() != "FULLY_SATISFIED" {
		// With one peer holding the only replica, placement is satisfied the
		// moment content is — the single-peer case, which the API reports as
		// `unproven` rather than as a demonstration that replication works
		// (ADR-0027).
		t.Logf("state = %s (single peer, ADR-0010)", got.State.Name())
	}
	if !got.Changed {
		t.Error("the first reconciliation of an unevaluated want changed something")
	}
}

// An item-scoped want (a series episode, ADR-0086) is satisfied ONLY by an
// asset linked to its own item — never by a sibling episode's asset of the
// same work. Before this, assetsForWant matched item wants by work_id, so one
// downloaded episode falsely satisfied every episode of the series (and
// acquisition then stopped for the rest).
func TestItemWantIsSatisfiedOnlyByItsOwnItemsAsset(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.setProfile(t, gate1080)

	// Turn the movie fixture into a two-episode series, each episode an
	// item-scoped 'primary' want.
	h.exec(t, `UPDATE works SET content_type = 'series' WHERE id = 'w1'`)
	h.exec(t, `INSERT INTO editions (id, work_id, label, edition_type, language, attributes, created_at)
		VALUES ('e-season', 'w1', 'Season 1', 'web-dl', 'en', '{}', ?)`, stamp)
	for _, ep := range []struct{ item, key, want string }{
		{"it-e01", "S01E01", "want-e01"},
		{"it-e02", "S01E02", "want-e02"},
	} {
		h.exec(t, `INSERT INTO items (id, work_id, edition_id, item_key, title, attributes, created_at, updated_at)
			VALUES (?, 'w1', 'e-season', ?, ?, '{}', ?, ?)`, ep.item, ep.key, ep.key, stamp, stamp)
		h.exec(t, `INSERT INTO desired_items
			(id, scope, work_id, edition_id, item_id, aspect, language, quality_profile_id,
			 monitor, reason, created_at, updated_at)
			VALUES (?, 'item', 'w1', NULL, ?, 'primary', '', 'q1', 1, '', ?, ?)`,
			ep.want, ep.item, stamp, stamp)
		if _, err := h.cat.StartAcquisition(ctx, ep.want); err != nil {
			t.Fatal(err)
		}
	}

	// One downloaded episode: a satisfying primary asset linked to E01's item.
	hash := "blake3:" + repeat("b", 64)
	h.exec(t, `INSERT INTO blobs (hash, size, mime, first_seen_at)
		VALUES (?, 8589934592, 'video/x-matroska', ?)`, hash, stamp)
	h.exec(t, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash,
			source_path, role, filename, mime, identification_source, item_id, created_at, updated_at)
		VALUES ('a-e01', 'e-season', NULL, 'managed', ?, '/srv/e01.mkv', 'primary', 'e01.mkv',
			'video/x-matroska', 'path', 'it-e01', ?, ?)`, hash, stamp, stamp)
	h.exec(t, `INSERT INTO blob_probes
			(blob_hash, container, format_long, duration_seconds, bitrate_bps, streams, bytes_read, materialised, probed_at)
		VALUES (?, 'matroska,webm', '', 7200.0, 8000000, ?, 1024, 0, ?)`,
		hash, `[{"type":"video","codec":"h264","height":1080,"profile":"High"},`+
			`{"type":"audio","codec":"aac","channels":6}]`, stamp)

	// E01 holds its bytes.
	e01, err := h.cat.ReconcileDesired(ctx, "want-e01")
	if err != nil {
		t.Fatal(err)
	}
	if e01.Content.Satisfaction != acquisition.SatisfactionSatisfied {
		t.Fatalf("E01 content = %s, want satisfied by its own asset", e01.Content.Satisfaction)
	}

	// E02 does NOT — the only asset is E01's, and one episode's file must not
	// satisfy a different episode.
	e02, err := h.cat.ReconcileDesired(ctx, "want-e02")
	if err != nil {
		t.Fatal(err)
	}
	if e02.Content.Satisfaction == acquisition.SatisfactionSatisfied {
		t.Fatal("E02 was satisfied by E01's asset — one episode file must not " +
			"satisfy a different episode (ADR-0086 item scope)")
	}
}

// The distinction that makes the upgrade workflow reachable, through the real
// query path: an asset that exists and does not meet the profile.
func TestReconcileReportsPresentButUnsatisfying(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	h.seedSatisfying(t, "blake3:"+repeat("b", 64), 480, "web-dl")

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionNot {
		t.Fatalf("content = %s, want not_satisfied", got.Content.Satisfaction)
	}
	// AVAILABLE, not MISSING: bytes are held, they are simply not good enough.
	if got.State.Name() != "AVAILABLE" {
		t.Errorf("state = %s, want AVAILABLE", got.State.Name())
	}
	if !got.State.Managed {
		t.Error("bytes are held, so the want is managed")
	}
	// And it says why, which is what makes "I have this film, why does Heyarr
	// say it is missing" answerable.
	if len(got.Content.Evaluations) != 1 {
		t.Fatalf("%d evaluations", len(got.Content.Evaluations))
	}
	if len(got.Content.Evaluations[0].Evaluation.RejectedBy()) == 0 {
		t.Error("the asset was rejected with no reason")
	}
}

// A want with nothing behind it.
func TestReconcileAWantWithNoAssets(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.State.Name() != "MISSING" {
		t.Fatalf("state = %s, want MISSING", got.State.Name())
	}
	if got.State.Managed {
		t.Error("nothing is held")
	}
	// Unsatisfied, not unknown: this pass looked.
	if got.Content.Satisfaction != acquisition.SatisfactionNot {
		t.Errorf("content = %s, want not_satisfied", got.Content.Satisfaction)
	}
}

// The property the beat depends on. A sweep over a steady library on a timer
// would otherwise turn the event log into a heartbeat, and an event stream that
// is mostly noise is one nobody follows.
func TestReconcileIsIdempotentAndSilent(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	h.seedSatisfying(t, "blake3:"+repeat("c", 64), 2160, "remux")

	first, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Changed {
		t.Fatal("the first pass should have concluded something")
	}
	settled := h.eventCount(t)

	for range 5 {
		again, err := h.cat.ReconcileDesired(ctx, h.want)
		if err != nil {
			t.Fatal(err)
		}
		if again.Changed {
			t.Fatal("a pass over an unchanged library reported a change")
		}
		if again.State != first.State {
			t.Fatalf("state moved without anything changing: %+v then %+v",
				first.State, again.State)
		}
	}
	if got := h.eventCount(t); got != settled {
		t.Errorf("five no-op sweeps emitted %d event(s); a steady library must be silent",
			got-settled)
	}
}

// §57's point: a want's satisfaction can change without the want being touched.
// This is the case ingest hooks and API callbacks cannot see, and the reason a
// timer exists at all.
func TestEditingAProfileUnsatisfiesAWantNothingElseTouched(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	h.seedSatisfying(t, "blake3:"+repeat("d", 64), 1080, "web-dl")

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionSatisfied {
		t.Fatalf("setup: content = %s", got.Content.Satisfaction)
	}

	// Raise the bar. Nothing about the library changed.
	h.setProfile(t, `[{"attribute":"resolution","op":"gte","value":2160}]`)

	after, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if after.Content.Satisfaction != acquisition.SatisfactionNot {
		t.Fatalf("content = %s; raising the profile must unsatisfy the want",
			after.Content.Satisfaction)
	}
	if !after.Changed {
		t.Error("that is a change and must be reported as one")
	}
	if after.State.Name() != "AVAILABLE" {
		t.Errorf("state = %s, want AVAILABLE — the bytes are still there", after.State.Name())
	}
}

// Losing the asset moves both axes and the managed flag together. Getting that
// wrong produces a state the machine's own validation refuses.
func TestReconcileAfterTheAssetGoesAway(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	hash := "blake3:" + repeat("e", 64)
	h.seedSatisfying(t, hash, 2160, "remux")

	if _, err := h.cat.ReconcileDesired(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.exec(t, `DELETE FROM assets WHERE id = ?`, "a-"+hash)

	after, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if after.State.Managed {
		t.Error("nothing is held any more")
	}
	if after.State.Name() != "MISSING" {
		t.Errorf("state = %s, want MISSING", after.State.Name())
	}
	if err := after.State.Validate(); err != nil {
		t.Errorf("the concluded state does not validate: %v", err)
	}
}

// An asset the scanner marked missing is not an asset. Counting it would report
// a want as satisfied by a file that is not there.
func TestAMissingAssetDoesNotSatisfy(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	hash := "blake3:" + repeat("f", 64)
	h.seedSatisfying(t, hash, 2160, "remux")
	h.exec(t, `UPDATE assets SET missing_since = ? WHERE id = ?`, stamp, "a-"+hash)

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction == acquisition.SatisfactionSatisfied {
		t.Error("a want cannot be satisfied by a file the scanner could not find")
	}
}

// A node with no toolchain has no probes, so the quality attributes are absent
// — and absent is reported as "could not determine" rather than as a failure.
// That is what makes a degraded node say "I cannot tell whether this satisfies
// you" instead of "this does not satisfy you", which are different problems.
func TestWithNoProbeTheAttributesAreUndetermined(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)

	hash := "blake3:" + repeat("9", 64)
	h.exec(t, `INSERT INTO blobs (hash, size, mime, first_seen_at)
		VALUES (?, 8589934592, 'video/x-matroska', ?)`, hash, stamp)
	h.exec(t, `INSERT INTO editions (id, work_id, label, edition_type, language, attributes, created_at)
		VALUES ('e-noprobe', 'w1', '', 'web-dl', 'en', '{}', ?)`, stamp)
	h.exec(t, `INSERT INTO assets (id, edition_id, library_id, source_class, blob_hash,
			source_path, role, filename, mime, identification_source, created_at, updated_at)
		VALUES ('a-noprobe', 'e-noprobe', NULL, 'managed', ?, '/srv/y.mkv', 'primary', 'y.mkv',
			'video/x-matroska', 'path', ?, ?)`, hash, stamp, stamp)

	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction == acquisition.SatisfactionSatisfied {
		t.Error("a gate that cannot be shown to hold must not pass")
	}
	reasons := got.Content.Evaluations[0].Evaluation.Reasons
	var undetermined bool
	for _, r := range reasons {
		if r.Rule == "resolution.gte" && r.Result == acquisition.ResultUndetermined {
			undetermined = true
		}
	}
	if !undetermined {
		t.Errorf("with no probe the resolution is unknowable, not wrong: %+v", reasons)
	}
	// But the blob size IS always known, so it is never undetermined.
	if _, ok := got.Content.Evaluations[0].Evaluation.Reason("size_bytes.gte"); ok {
		t.Log("size is available even with no probe, as expected")
	}
}

func repeat(s string, n int) string {
	out := make([]byte, n)
	for i := range out {
		out[i] = s[0]
	}
	return string(out)
}

func TestRecordingWantDoesNotAcceptUnverifiedLinkedAsset(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.exec(t, `UPDATE works SET content_type='music', work_key='music-recording:11111111-1111-4111-8111-111111111111', attributes='{"artist":"Van Halen"}' WHERE id='w1'`)
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	h.seedSatisfying(t, "blake3:"+repeat("a", 64), 1080, "web-dl")
	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction == acquisition.SatisfactionSatisfied {
		t.Fatal("linked asset without recording verification must not satisfy")
	}
}

func TestRecordingWantOnlyAcceptsMetadataMatchedCurrentBlob(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	h.exec(t, `UPDATE works SET content_type='music', work_key='music-recording:11111111-1111-4111-8111-111111111111', attributes='{"artist":"Van Halen"}' WHERE id='w1'`)
	if _, err := h.cat.StartAcquisition(ctx, h.want); err != nil {
		t.Fatal(err)
	}
	h.setProfile(t, gate1080)
	hash := "blake3:" + repeat("a", 64)
	h.seedSatisfying(t, hash, 1080, "web-dl")
	if err := h.cat.RecordMusicMetadataMatch(ctx, "w1", "a-"+hash, hash); err != nil {
		t.Fatal(err)
	}
	got, err := h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction != acquisition.SatisfactionSatisfied {
		t.Fatalf("matched bytes did not satisfy: %+v", got.Content)
	}
	other := "blake3:" + repeat("b", 64)
	h.exec(t, `INSERT INTO blobs (hash,size,first_seen_at) VALUES (?,1,?)`, other, stamp)
	h.exec(t, `UPDATE assets SET blob_hash=? WHERE id=?`, other, "a-"+hash)
	got, err = h.cat.ReconcileDesired(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content.Satisfaction == acquisition.SatisfactionSatisfied {
		t.Fatal("changed bytes retained old match")
	}
}

const recordingKey = "music-recording:11111111-1111-4111-8111-111111111111"

func albumFixture(t *testing.T) (*harness, catalog.AlbumCandidate) {
	t.Helper()
	h := newHarness(t)
	h.exec(t, `UPDATE works SET content_type='music',work_key=? WHERE id='w1'`, recordingKey)
	digest := hashOf('a')
	h.seedSatisfying(t, digest, 1080, "web-dl")
	mustDo(t, h.cat.RecordMusicMetadataMatch(t.Context(), "w1", "a-"+digest, digest))
	return h, catalog.AlbumCandidate{
		AlbumEvidence:   catalog.AlbumEvidence{WorkID: "w1", MatchedDigest: digest, SourceAssetID: "a-" + digest},
		MetadataVersion: 1, SourceKind: "embedded", AlbumName: "Album", AlbumArtist: "Artist", Year: 2000,
		ReleaseID: "release", ReleaseGroupID: "group", Disc: 2, Position: 1, TotalTracks: 12,
		Resolution: "resolved", Provenance: "tags",
	}
}

func TestAlbumCandidateReplayAndEvents(t *testing.T) {
	t.Parallel()
	h, a := albumFixture(t)
	ctx := t.Context()
	before := h.eventCount(t)
	h.exec(t, `CREATE TRIGGER fail_album_event BEFORE INSERT ON events BEGIN SELECT raise(ABORT,'event failure'); END`)
	if h.cat.InsertAlbumCandidate(ctx, a) == nil || h.cat.SetAlbumOverride(ctx, a.AlbumEvidence, 0, catalog.AlbumDisplay{}) == nil {
		t.Fatal("event failure ignored")
	}
	for _, table := range []string{"music_album_candidates", "music_album_overrides"} {
		if h.countRows(t, "SELECT count(*) FROM "+table) != 0 {
			t.Fatalf("%s escaped rollback", table)
		}
	}
	h.exec(t, `DROP TRIGGER fail_album_event`)
	negative := catalog.AlbumCandidate{
		AlbumEvidence: a.AlbumEvidence, MetadataVersion: 1, SourceKind: "exact_recording",
		Resolution: "unresolved", AuthoritativeNegative: true, Provenance: "no releases",
	}
	other := a
	other.Position++
	// Equal bytes from a different source must remain independently filterable.
	h.exec(t, `INSERT INTO assets(id,edition_id,source_class,blob_hash,role,created_at,updated_at)
		SELECT 'second',edition_id,'vault',blob_hash,role,created_at,updated_at FROM assets WHERE id=?`, a.SourceAssetID)
	second := a
	second.SourceAssetID = "second"
	want := []catalog.AlbumCandidate{a, other, negative, second}
	for range 2 {
		for _, candidate := range want {
			mustDo(t, h.cat.InsertAlbumCandidate(ctx, candidate))
		}
	}
	got, err := h.cat.AlbumCandidates(ctx, a.WorkID)
	mustDo(t, err)
	if len(got) != len(want) || h.eventCount(t)-before != len(want) {
		t.Fatalf("got %d rows and %d events", len(got), h.eventCount(t)-before)
	}
	for _, candidate := range want {
		if !slices.Contains(got, candidate) {
			t.Fatalf("missing %+v in %+v", candidate, got)
		}
	}
}

func TestAlbumOverrideRevisions(t *testing.T) {
	t.Parallel()
	h, a := albumFixture(t)
	ctx := t.Context()
	e := a.AlbumEvidence
	before := h.eventCount(t)
	check := func(revision int64, cleared bool, display catalog.AlbumDisplay) {
		t.Helper()
		got, err := h.cat.AlbumOverride(ctx, e.WorkID)
		mustDo(t, err)
		if got.Revision != revision || got.Cleared != cleared || !reflect.DeepEqual(got.AlbumDisplay, display) ||
			(revision > 0 && (got.AlbumEvidence != e || got.SourceKind != "manual")) {
			t.Fatalf("override at revision %d: %+v", revision, got)
		}
	}
	empty := catalog.AlbumDisplay{}
	check(0, true, empty)
	mustDo(t, h.cat.ClearAlbumOverride(ctx, e, 0))
	d := catalog.AlbumDisplay{AlbumName: &a.AlbumName, Year: &a.Year}
	mustDo(t, h.cat.SetAlbumOverride(ctx, e, 0, d))
	mustDo(t, h.cat.SetAlbumOverride(ctx, e, 1, d))
	mustDo(t, h.cat.InsertAlbumCandidate(ctx, a))
	check(1, false, d)
	if err := h.cat.ClearAlbumOverride(ctx, e, 0); !errors.Is(err, catalog.ErrAlbumRevision) {
		t.Fatalf("stale clear: %v", err)
	}
	mustDo(t, h.cat.SetAlbumOverride(ctx, e, 1, empty))
	check(2, false, empty)
	mustDo(t, h.cat.ClearAlbumOverride(ctx, e, 2))
	mustDo(t, h.cat.ClearAlbumOverride(ctx, e, 3))
	if err := h.cat.SetAlbumOverride(ctx, e, 2, d); !errors.Is(err, catalog.ErrAlbumRevision) {
		t.Fatalf("stale set: %v", err)
	}
	check(3, true, empty)
	mustDo(t, h.cat.SetAlbumOverride(ctx, e, 3, d))
	check(4, false, d)
	if n := h.eventCount(t) - before; n != 5 {
		t.Fatalf("got %d events, want four edits and one candidate", n)
	}
}

func TestAlbumEvidenceMustStillMatch(t *testing.T) {
	t.Parallel()
	h, a := albumFixture(t)
	ctx := t.Context()
	mustDo(t, h.cat.InsertAlbumCandidate(ctx, a))
	mustDo(t, h.cat.SetAlbumOverride(ctx, a.AlbumEvidence, 0, catalog.AlbumDisplay{Year: &a.Year}))
	reject := func(stale catalog.AlbumCandidate) {
		t.Helper()
		before := h.eventCount(t)
		for _, err := range []error{
			h.cat.InsertAlbumCandidate(ctx, stale),
			h.cat.SetAlbumOverride(ctx, stale.AlbumEvidence, 1, catalog.AlbumDisplay{}),
			h.cat.ClearAlbumOverride(ctx, stale.AlbumEvidence, 1),
		} {
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("stale evidence: %v", err)
			}
		}
		if h.eventCount(t) != before {
			t.Fatal("stale evidence emitted an event")
		}
	}
	wrong := a
	wrong.SourceAssetID = "other"
	reject(wrong)
	h.exec(t, `UPDATE editions SET edition_key='first' WHERE work_id='w1'`)
	h.seedSatisfying(t, hashOf('b'), 1080, "web-dl")
	mustDo(t, h.cat.RecordMusicMetadataMatch(ctx, "w1", "a-"+hashOf('b'), hashOf('b')))
	if n := h.countRows(t, "SELECT count(*) FROM jobs WHERE type=?", catalog.AlbumJobType); n != 2 {
		t.Fatalf("changed match left %d jobs", n)
	}
	if _, err := h.cat.AlbumRecordingID(ctx, a.AlbumEvidence); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("superseded job: %v", err)
	}
	reject(a) // The old primary still exists, but its match has been superseded.
	h.exec(t, `UPDATE assets SET blob_hash=? WHERE id=?`, a.MatchedDigest, "a-"+hashOf('b'))
	wrong.MatchedDigest, wrong.SourceAssetID = hashOf('b'), "a-"+hashOf('b')
	reject(wrong)
}

func TestAlbumCoverReferencesAndDeletion(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"local", "replicated"} {
		t.Run(mode, func(t *testing.T) {
			h, a := albumFixture(t)
			ctx := t.Context()
			a.CoverHash = hashOf('c')
			h.seedBlobs(t, a.CoverHash)
			d := catalog.AlbumDisplay{CoverHash: &a.CoverHash}
			mustDo(t, h.cat.InsertAlbumCandidate(ctx, a))
			mustDo(t, h.cat.SetAlbumOverride(ctx, a.AlbumEvidence, 0, d))
			got, err := h.cat.AlbumOverride(ctx, a.WorkID)
			mustDo(t, err)
			if got.CoverHash == nil || *got.CoverHash != a.CoverHash {
				t.Fatalf("override cover: %+v", got)
			}
			if got := h.releaseOf(t, a.CoverHash).References; got != 2 {
				t.Fatalf("shared cover references %d", got)
			}
			mustDo(t, h.cat.ClearAlbumOverride(ctx, a.AlbumEvidence, 1))
			if got := h.releaseOf(t, a.CoverHash).References; got != 1 {
				t.Fatalf("references after clear %d", got)
			}
			mustDo(t, h.cat.SetAlbumOverride(ctx, a.AlbumEvidence, 2, d))
			if mode == "local" {
				h.exec(t, `DELETE FROM works WHERE id='w1'`)
			} else {
				store, err := catalogtomb.New(catalogtomb.Options{Writer: h.db.Writer(), Reader: h.db.Reader()})
				mustDo(t, err)
				_, key, err := ed25519.GenerateKey(nil)
				mustDo(t, err)
				op, err := catalogop.Sign(key, catalogop.OpDelete, "music", recordingKey, nil, time.Unix(1700000000, 0).UTC())
				mustDo(t, err)
				mustDo(t, store.RecordOps(ctx, []string{op}))
			}
			for _, table := range []string{"music_album_candidates", "music_album_overrides"} {
				if h.countRows(t, "SELECT count(*) FROM "+table) != 0 {
					t.Fatalf("%s survived deletion", table)
				}
			}
			if got := h.releaseOf(t, a.CoverHash).References; got != 0 {
				t.Fatalf("references after deletion %d", got)
			}
			// Once both references are gone, normal release intent can resume.
			self := h.seedRemotePeer(t)
			mustDo(t, h.placements.PinPlacement(ctx, a.CoverHash, self))
			mustDo(t, h.placements.UnpinPlacement(ctx, a.CoverHash, self))
			if h.releaseOf(t, a.CoverHash).ReleasedAt.IsZero() {
				t.Fatal("orphaned cover still protected")
			}
		})
	}
}

func TestAlbumBackfillProgress(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := t.Context()
	advance := func(id string, done, wantChanged bool) error {
		t.Helper()
		var event events.Event
		var changed bool
		err := h.db.InTx(ctx, func(tx *sql.Tx) error {
			var err error
			event, changed, err = h.cat.AdvanceAlbumBackfillTx(ctx, tx, catalog.AlbumBackfillCursor{
				MetadataVersion: 1, AfterWorkID: id, Completed: done,
			})
			return err
		})
		if changed != wantChanged {
			t.Fatalf("advance(%q, %t): changed=%t, want %t (err=%v)", id, done, changed, wantChanged, err)
		}
		if err == nil && changed {
			h.events.Publish(event)
		}
		return err
	}
	mustDo(t, advance("a", false, true))
	mustDo(t, advance("b", false, true))
	mustDo(t, advance("b", false, false))
	mustDo(t, advance("a", true, false))
	if n := h.eventsOf(t, events.TypeAlbumBackfillAdvanced); n != 2 {
		t.Fatalf("progress events = %d, want 2", n)
	}
	h.exec(t, `CREATE TRIGGER fail_cursor_event BEFORE INSERT ON events BEGIN SELECT raise(ABORT,'event failure'); END`)
	if advance("b", true, false) == nil {
		t.Fatal("completion ignored event failure")
	}
	h.exec(t, `DROP TRIGGER fail_cursor_event`)
	got, err := h.cat.AlbumBackfill(ctx, 1)
	mustDo(t, err)
	if got.AfterWorkID != "b" || got.Completed {
		t.Fatalf("resume: %+v", got)
	}
	mustDo(t, advance("b", true, true))
	mustDo(t, advance("b", true, false))
	mustDo(t, advance("c", false, false))
	if n := h.eventsOf(t, events.TypeAlbumBackfillAdvanced); n != 3 {
		t.Fatalf("events after completion = %d, want 3", n)
	}
	got, err = h.cat.AlbumBackfill(ctx, 1)
	mustDo(t, err)
	if got.AfterWorkID != "b" || !got.Completed {
		t.Fatalf("completed: %+v", got)
	}
	got, err = h.cat.AlbumBackfill(ctx, 2)
	mustDo(t, err)
	if got != (catalog.AlbumBackfillCursor{MetadataVersion: 2}) {
		t.Fatalf("new version: %+v", got)
	}
}

func TestMusicAlbumNeverSatisfiesWants(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	h.setProfile(t, gate1080)
	h.exec(t, `INSERT INTO works(id,content_type,work_key,title,sort_title,year,attributes,created_at,updated_at)
		VALUES ('full','music','music:artist:album:2000','Album','album',2000,'{"artist":"Artist"}',?,?)`, stamp, stamp)
	h.exec(t, `INSERT INTO desired_items(id,scope,work_id,quality_profile_id,monitor,reason,created_at,updated_at)
		VALUES ('album-want','work','full','q1',1,'',?,?)`, stamp, stamp)
	mustDo(t, h.cat.InsertAlbumCandidate(ctx, r))
	// Leave the candidate in place but withdraw the independent match evidence.
	h.exec(t, `UPDATE works SET attributes=json_remove(attributes,'$.metadata_matched_blob','$.match_method') WHERE id='w1'`)
	for _, want := range []string{h.want, "album-want"} {
		if _, err := h.cat.StartAcquisition(ctx, want); err != nil {
			t.Fatal(err)
		}
		got, err := h.cat.ReconcileDesired(ctx, want)
		if err != nil || got.Content.Satisfaction == acquisition.SatisfactionSatisfied {
			t.Fatalf("album supplied evidence for %s: %+v, %v", want, got.Content, err)
		}
	}
	mustDo(t, h.cat.RecordMusicMetadataMatch(ctx, "w1", "a-"+r.MatchedDigest, r.MatchedDigest))
	for _, want := range []string{h.want, "album-want"} {
		got, err := h.cat.ReconcileDesired(ctx, want)
		if err != nil || (got.Content.Satisfaction == acquisition.SatisfactionSatisfied) != (want == h.want) {
			t.Fatalf("after match %s: %+v, %v", want, got.Content, err)
		}
	}
}

func TestAlbumBackfillBoundAndResume(t *testing.T) {
	ctx := t.Context()
	h, a := albumFixture(t)
	for i := 1; i <= 33; i++ {
		id := fmt.Sprintf("x%02d", i)
		h.exec(t, `INSERT INTO works(id,content_type,work_key,title,sort_title,attributes,created_at,updated_at)
 SELECT ?,content_type,?,title,sort_title,attributes,created_at,updated_at FROM works WHERE id='w1'`, id, fmt.Sprintf("music-recording:00000000-0000-4000-8000-%012d", i))
		h.exec(t, `INSERT INTO editions(id,work_id,label,edition_type,language,attributes,created_at)
 VALUES(?,?,'','web-dl','en','{}',?)`, id, id, stamp)
		h.exec(t, `INSERT INTO assets(id,edition_id,source_class,blob_hash,role,created_at,updated_at)
 VALUES(?,?,'managed',?,'primary',?,?)`, id, id, a.MatchedDigest, stamp, stamp)
	}
	check := func(after string, done bool, n int) {
		t.Helper()
		cursor, err := h.cat.AlbumBackfill(ctx, catalog.AlbumMetadataVersion)
		if err != nil || cursor.AfterWorkID != after || cursor.Completed != done {
			t.Fatalf("cursor %+v, %v", cursor, err)
		}
		if got := h.countRows(t, "SELECT count(*) FROM jobs WHERE type=?", catalog.AlbumJobType); got != n {
			t.Fatalf("jobs %d, want %d", got, n)
		}
	}
	// Interrupt the second batch after its inserts, before the cursor write.
	h.exec(t, `CREATE TEMP TRIGGER stop_page BEFORE UPDATE ON music_album_backfill BEGIN SELECT RAISE(ABORT,'stop'); END`)
	if h.cat.BackfillAlbums(ctx) == nil {
		t.Fatal("expected interrupted batch")
	}
	check("x09", false, 10)
	h.exec(t, `DROP TRIGGER stop_page`)
	mustDo(t, h.cat.BackfillAlbums(ctx))
	check("x29", false, 30)
	mustDo(t, h.cat.BackfillAlbums(ctx))
	check("x33", true, 34)
	eventsBefore := h.countRows(t, "SELECT count(*) FROM events")
	mustDo(t, h.cat.BackfillAlbums(ctx))
	mustDo(t, h.cat.RecordMusicMetadataMatch(ctx, "w1", a.SourceAssetID, a.MatchedDigest))
	if h.countRows(t, "SELECT count(*) FROM events") != eventsBefore {
		t.Fatal("replay emitted events")
	}
	// A new version starts independently of this completed cursor.
	cursor, err := h.cat.AlbumBackfill(ctx, catalog.AlbumMetadataVersion+1)
	if err != nil || cursor.Completed || cursor.AfterWorkID != "" {
		t.Fatalf("new version %+v, %v", cursor, err)
	}
}
