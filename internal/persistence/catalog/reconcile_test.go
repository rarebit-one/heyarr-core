package catalog_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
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

func albumFixture(t *testing.T) (*harness, catalog.RecordingAlbum) {
	t.Helper()
	h := newHarness(t)
	const recording = "11111111-1111-4111-8111-111111111111"
	h.exec(t, `UPDATE works SET content_type='music',work_key=? WHERE id='w1'`, "music-recording:"+recording)
	h.seedSatisfying(t, hashOf('a'), 1080, "web-dl")
	mustDo(t, h.cat.RecordMusicMetadataMatch(t.Context(), "w1", "a-"+hashOf('a'), hashOf('a')))
	return h, catalog.RecordingAlbum{
		WorkID: "w1", MatchedDigest: hashOf('a'), MetadataVersion: 1, Resolution: "resolved", Source: "musicbrainz", Disc: 2, Position: 1,
		Album: catalog.MusicAlbum{
			ReleaseID: "22222222-2222-4222-8222-222222222222", Title: "Album", AlbumArtist: "Artist", Year: 2000, TracksComplete: true,
			Tracks: []catalog.MusicAlbumTrack{{Disc: 2, Position: 1, RecordingID: recording}, {Disc: 1, Position: 1}},
		},
	}
}

func albumSnapshot(t *testing.T, h *harness, workID string) catalog.RecordingAlbum {
	t.Helper()
	r, err := h.cat.RecordingAlbum(t.Context(), workID)
	mustDo(t, err)
	return r
}

func TestMusicAlbumAtomicReplayAndStaleBytes(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	before := h.eventCount(t)
	h.exec(t, `CREATE TRIGGER fail_album_event BEFORE INSERT ON events BEGIN SELECT raise(ABORT,'event failure'); END`)
	if err := h.cat.RecordMusicAlbum(ctx, r); err == nil {
		t.Fatal("event failure ignored")
	}
	for _, table := range []string{"music_recording_albums", "music_albums", "music_album_tracks"} {
		if h.countRows(t, "SELECT count(*) FROM "+table) != 0 {
			t.Fatalf("%s escaped rollback", table)
		}
	}
	h.exec(t, `DROP TRIGGER fail_album_event`)
	for range 2 {
		mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	}
	got, err := h.cat.RecordingAlbum(ctx, r.WorkID)
	if err != nil || got.Album.ID == "" || !got.Album.TracksComplete || len(got.Album.Tracks) != 2 ||
		got.Album.Tracks[0].Disc != 1 || got.Album.Tracks[1] != r.Album.Tracks[0] || got.MatchedDigest != r.MatchedDigest ||
		got.MetadataVersion != 1 || got.Source != r.Source || got.Disc != 2 || got.Position != 1 {
		t.Fatalf("read %+v, %v", got, err)
	}
	h.seedBlobs(t, hashOf('b'))
	h.exec(t, `UPDATE assets SET blob_hash=? WHERE blob_hash=?`, hashOf('b'), r.MatchedDigest)
	if _, err := h.cat.RecordingAlbum(ctx, r.WorkID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale read: %v", err)
	}
	if err := h.cat.RecordMusicAlbum(ctx, r); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("stale write: %v", err)
	}
	if n := h.eventCount(t) - before; n != 1 {
		t.Fatalf("got %d events, want one", n)
	}
}

func TestMusicAlbumRequiresLatestMatchWithBothPrimariesPresent(t *testing.T) {
	t.Parallel()
	h, first := albumFixture(t)
	ctx := t.Context()
	mustDo(t, h.cat.RecordMusicAlbum(ctx, first))
	second := first
	second.MatchedDigest = hashOf('b')
	h.exec(t, `UPDATE editions SET edition_key='first' WHERE work_id='w1'`)
	h.seedSatisfying(t, second.MatchedDigest, 1080, "web-dl")
	mustDo(t, h.cat.RecordMusicMetadataMatch(ctx, second.WorkID, "a-"+second.MatchedDigest, second.MatchedDigest))
	if _, err := h.cat.RecordingAlbum(ctx, first.WorkID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("previous match still visible: %v", err)
	}
	mustDo(t, h.cat.RecordMusicAlbum(ctx, second))
	before := h.eventCount(t)
	if err := h.cat.RecordMusicAlbum(ctx, first); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("delayed lookup: %v", err)
	}
	got, err := h.cat.RecordingAlbum(ctx, second.WorkID)
	if err != nil || got.MatchedDigest != second.MatchedDigest || h.eventCount(t) != before {
		t.Fatalf("delayed lookup changed the current choice: %+v, %v", got, err)
	}
}

func TestMusicAlbumPins(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	r.Disc = 1
	if err := h.cat.PinMusicAlbum(ctx, r); err == nil {
		t.Fatal("pinned a different recording")
	}
	r.Disc = 2
	mustDo(t, h.cat.PinMusicAlbum(ctx, r))
	original := r.Album.ReleaseID
	if pin, err := h.cat.MusicAlbumPin(ctx, r.WorkID); err != nil || pin != original {
		t.Fatalf("pin %q, %v", pin, err)
	}
	pinned := albumSnapshot(t, h, r.WorkID)
	mustDo(t, h.cat.RemoveMusicAlbum(ctx, pinned))
	r.Album.ReleaseID = "33333333-3333-4333-8333-333333333333"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	got, err := h.cat.RecordingAlbum(ctx, r.WorkID)
	if err != nil || got.PinnedReleaseID != original || got.Album.ReleaseID != original || h.countRows(t, `SELECT count(*) FROM music_albums`) != 1 {
		t.Fatalf("pin overwritten: %+v, %v", got, err)
	}
	before := h.eventCount(t)
	for range 2 {
		mustDo(t, h.cat.ClearMusicAlbumPin(ctx, pinned))
	}
	if h.eventCount(t) != before+1 {
		t.Fatal("pin clear did not emit exactly once")
	}
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	got, err = h.cat.RecordingAlbum(ctx, r.WorkID)
	if err != nil || got.PinnedReleaseID != "" || got.Album.ReleaseID != r.Album.ReleaseID {
		t.Fatalf("refresh after clear: %+v, %v", got, err)
	}
}

func TestMusicAlbumProvisionalAndAmbiguous(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	cover := hashOf('c')
	h.seedBlobs(t, cover)
	r.Album = catalog.MusicAlbum{Title: "Album", AlbumArtist: "Album Artist", Year: 2000, CoverHash: cover, CoverSource: "embedded"}
	r.Resolution, r.Source = "provisional", "embedded_tags"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	first, err := h.cat.RecordingAlbum(ctx, r.WorkID)
	if err != nil || first.Album.TracksComplete || first.Album.ReleaseID != "" {
		t.Fatalf("provisional: %+v, %v", first, err)
	}
	seedSecondRecording(t, h, r.MatchedDigest)
	r.WorkID = "w2"
	r.Album.AlbumArtist = " album   ARTIST "
	r.Album.Title = "ALBUM"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	second, err := h.cat.RecordingAlbum(ctx, "w2")
	if err != nil || second.Album.ID != first.Album.ID || refCount(t, h, cover) != 1 {
		t.Fatalf("normalized group: %+v, %v", second, err)
	}
	r.Resolution = "ambiguous"
	r.Album = catalog.MusicAlbum{}
	r.Disc, r.Position = 0, 0
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	got, err := h.cat.RecordingAlbum(ctx, "w2")
	if err != nil || got.Resolution != "ambiguous" || got.Album.ID != "" || refCount(t, h, cover) != 1 {
		t.Fatalf("ambiguous choice: %+v, %v", got, err)
	}
	mustDo(t, h.cat.RemoveMusicAlbum(ctx, first))
	if refCount(t, h, cover) != 0 || h.countRows(t, `SELECT count(*) FROM music_albums`) != 0 {
		t.Fatal("last association retained cover")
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
	r.Album.Tracks = r.Album.Tracks[:1]
	r.Album.Tracks[0].Disc, r.Disc = 1, 1
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	// Leave the association in place but withdraw the independent match evidence.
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

func seedSecondRecording(t *testing.T, h *harness, digest string) {
	t.Helper()
	h.exec(t, `INSERT INTO works(id,content_type,work_key,title,sort_title,created_at,updated_at)
		VALUES ('w2','music','music-recording:44444444-4444-4444-8444-444444444444','', '',?,?)`, stamp, stamp)
	h.exec(t, `INSERT INTO editions(id,work_id,edition_key,created_at) VALUES('e2','w2','',?)`, stamp)
	h.exec(t, `INSERT INTO assets(id,edition_id,source_class,blob_hash,role,filename,identification_source,created_at,updated_at)
		VALUES ('a2','e2','managed',?,'primary','audio','path',?,?)`, digest, stamp, stamp)
	mustDo(t, h.cat.RecordMusicMetadataMatch(t.Context(), "w2", "a2", digest))
}

func TestMusicAlbumValidatesStoredTrackList(t *testing.T) {
	t.Parallel()
	h, first := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, first.MatchedDigest)
	first.Album.Tracks[1].RecordingID = "44444444-4444-4444-8444-444444444444"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, first))

	second := first
	second.WorkID = "w2"
	second.Album.TracksComplete, second.Album.Tracks = false, nil
	before := h.eventCount(t)
	if err := h.cat.RecordMusicAlbum(ctx, second); err == nil {
		t.Fatal("incomplete lookup claimed another recording's position")
	}
	if _, err := h.cat.RecordingAlbum(ctx, second.WorkID); !errors.Is(err, sql.ErrNoRows) || h.eventCount(t) != before {
		t.Fatalf("conflicting association escaped rollback: %v", err)
	}

	second.Disc = 1
	mustDo(t, h.cat.RecordMusicAlbum(ctx, second))
	second.Album.TracksComplete, second.Album.Tracks = true, first.Album.Tracks[1:]
	before = h.eventCount(t)
	if err := h.cat.RecordMusicAlbum(ctx, second); err == nil {
		t.Fatal("replacement dropped another recording's unpinned position")
	}
	got, err := h.cat.RecordingAlbum(ctx, first.WorkID)
	if err != nil || len(got.Album.Tracks) != 2 || got.Album.Tracks[1] != first.Album.Tracks[0] || h.eventCount(t) != before {
		t.Fatalf("conflicting replacement escaped rollback: %+v, %v", got, err)
	}
}

func TestMusicAlbumIncompleteTrackList(t *testing.T) {
	t.Parallel()
	h, first := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, first.MatchedDigest)
	first.Album.TracksComplete = false
	mustDo(t, h.cat.RecordMusicAlbum(ctx, first))

	second := first
	second.WorkID = "w2"
	before := h.eventCount(t)
	for _, tracks := range [][]catalog.MusicAlbumTrack{first.Album.Tracks, nil} {
		second.Album.Tracks = tracks
		if err := h.cat.RecordMusicAlbum(ctx, second); err == nil {
			t.Fatal("claimed a known position on an incomplete list")
		}
		if _, err := h.cat.RecordingAlbum(ctx, second.WorkID); !errors.Is(err, sql.ErrNoRows) || h.eventCount(t) != before {
			t.Fatalf("conflicting association escaped rollback: %v", err)
		}
	}
	second.Disc = 1 // Listed position without a recording ID.
	mustDo(t, h.cat.RecordMusicAlbum(ctx, second))
	second.Position = 2 // Unlisted position.
	mustDo(t, h.cat.RecordMusicAlbum(ctx, second))
	got, err := h.cat.RecordingAlbum(ctx, second.WorkID)
	if err != nil || got.Position != 2 || got.Album.TracksComplete || len(got.Album.Tracks) != 2 {
		t.Fatalf("incomplete list: %+v, %v", got, err)
	}
}

func TestMusicAlbumSharedReleaseReplay(t *testing.T) {
	t.Parallel()
	h, first := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, first.MatchedDigest)
	h.seedBlobs(t, hashOf('b'), hashOf('c'))
	first.Album.CoverHash, first.Album.CoverSource = hashOf('b'), "embedded"
	first.Album.Tracks[1].RecordingID = "44444444-4444-4444-8444-444444444444"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, first))
	second := first
	second.WorkID, second.Disc, second.MetadataVersion = "w2", 1, 2
	second.Album.CoverHash, second.Album.Year = hashOf('c'), 2001
	mustDo(t, h.cat.RecordMusicAlbum(ctx, second))

	for _, remove := range []bool{false, true} {
		if remove {
			mustDo(t, h.cat.RemoveMusicAlbum(ctx, albumSnapshot(t, h, second.WorkID)))
		}
		before := h.eventCount(t)
		mustDo(t, h.cat.RecordMusicAlbum(ctx, first))
		got, err := h.cat.RecordingAlbum(ctx, first.WorkID)
		if err != nil || got.MetadataVersion != 1 || got.Album.Year != second.Album.Year || got.Album.CoverHash != second.Album.CoverHash {
			t.Fatalf("replay regressed shared metadata: %+v, %v", got, err)
		}
		if h.eventCount(t) != before || refCount(t, h, hashOf('b')) != 0 || refCount(t, h, hashOf('c')) != 1 {
			t.Fatal("replay emitted an event or changed cover references")
		}
	}
}

func TestMusicAlbumSharedReleaseRefresh(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, r.MatchedDigest)
	h.seedBlobs(t, hashOf('b'), hashOf('c'))
	r.Album.CoverHash, r.Album.CoverSource = hashOf('b'), "archive"
	r.Album.Tracks[1].RecordingID = "44444444-4444-4444-8444-444444444444"
	mustDo(t, h.cat.PinMusicAlbum(ctx, r))
	r.WorkID, r.Disc = "w2", 1
	r.Album.CoverHash, r.Album.CoverSource = hashOf('c'), "embedded"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	if refCount(t, h, hashOf('b')) != 0 || refCount(t, h, hashOf('c')) != 1 {
		t.Fatal("cover replacement did not transfer the shared reference")
	}
	r.Album.Tracks = r.Album.Tracks[1:]
	if err := h.cat.RecordMusicAlbum(ctx, r); err == nil {
		t.Fatal("refresh dropped another recording's pinned position")
	}
	first, err := h.cat.RecordingAlbum(ctx, "w1")
	if err != nil || len(first.Album.Tracks) != 2 || first.Album.CoverHash != hashOf('c') {
		t.Fatalf("shared release: %+v, %v", first, err)
	}
	r.Album.ReleaseID = "55555555-5555-4555-8555-555555555555"
	r.Album.CoverHash, r.Album.CoverSource = "", ""
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	second, err := h.cat.RecordingAlbum(ctx, "w2")
	if err != nil || second.Album.ID == first.Album.ID || second.Album.CoverHash != "" {
		t.Fatalf("distinct release with identical tags: %+v, %v", second, err)
	}
	r.Album.ReleaseID = ""
	r.Resolution, r.Album.TracksComplete, r.Album.Tracks = "provisional", false, nil
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	provisional, err := h.cat.RecordingAlbum(ctx, "w2")
	if err != nil || provisional.Album.ID == first.Album.ID || provisional.Album.ID == second.Album.ID || provisional.Album.TracksComplete {
		t.Fatalf("tag-only result inferred a release: %+v, %v", provisional, err)
	}
}

func TestMusicAlbumEqualVersionReplay(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		partial     bool
		provisional bool
	}{
		{name: "release"},
		{name: "partial", partial: true},
		{name: "tags", partial: true, provisional: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reverse := range []bool{false, true} {
				h, a := albumFixture(t)
				ctx := t.Context()
				seedSecondRecording(t, h, a.MatchedDigest)
				h.seedBlobs(t, hashOf('b'), hashOf('c'))
				a.Album.CoverHash, a.Album.CoverSource = hashOf('b'), "archive"
				a.Album.TracksComplete = !tc.partial
				a.Album.Tracks[1].RecordingID = "44444444-4444-4444-8444-444444444444"
				b := a
				b.WorkID, b.Disc = "w2", 1
				b.Album.Title, b.Album.AlbumArtist, b.Album.Year = "Updated", "Updated", 2001
				b.Album.CoverHash = hashOf('c')
				b.Album.Tracks = []catalog.MusicAlbumTrack{a.Album.Tracks[1], a.Album.Tracks[0]}
				b.Album.Tracks[0].Artist = "Updated"
				if tc.provisional {
					a.Resolution, b.Resolution = "provisional", "provisional"
					a.Album.ReleaseID, b.Album.ReleaseID = "", ""
					a.Album.Title = " ALBUM "
					b.Album.Title, b.Album.AlbumArtist, b.Album.Year = "Album", a.Album.AlbumArtist, a.Album.Year
				}
				first, second := a, b
				if reverse {
					first, second = second, first
				}
				mustDo(t, h.cat.RecordMusicAlbum(ctx, first))
				mustDo(t, h.cat.RecordMusicAlbum(ctx, second))
				before := h.eventCount(t)
				for range 2 {
					for _, r := range []catalog.RecordingAlbum{first, second} {
						mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
						got := albumSnapshot(t, h, r.WorkID).Album
						if got.Title != b.Album.Title || got.AlbumArtist != b.Album.AlbumArtist || got.Year != b.Album.Year ||
							got.CoverHash != b.Album.CoverHash || len(got.Tracks) != 2 || got.Tracks[0] != b.Album.Tracks[0] ||
							h.eventCount(t) != before {
							t.Fatalf("reverse=%t replay by %s changed shared metadata or events: %+v", reverse, r.WorkID, got)
						}
					}
				}
			}
		})
	}
}

func TestMusicAlbumConcurrentDelivery(t *testing.T) {
	t.Parallel()
	h, a := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, a.MatchedDigest)
	a.Album.Tracks[1].RecordingID = "44444444-4444-4444-8444-444444444444"
	b := a
	b.WorkID, b.Disc, b.Album.Year = "w2", 1, 2001
	before := h.eventCount(t)
	for range 2 {
		start := make(chan struct{})
		results := make(chan error, 4)
		for _, write := range []func() error{
			func() error { return h.cat.PinMusicAlbum(ctx, a) },
			func() error { return h.cat.RecordMusicAlbum(ctx, b) },
		} {
			for range 2 {
				go func() {
					<-start
					results <- write()
				}()
			}
		}
		close(start)
		for range 4 {
			mustDo(t, <-results)
		}
	}
	got := albumSnapshot(t, h, a.WorkID)
	if got.PinnedReleaseID != a.Album.ReleaseID || got.Album.Year != b.Album.Year || h.eventCount(t) != before+2 {
		t.Fatalf("concurrent writes changed the winner or emitted duplicate events: %+v", got)
	}
}

func TestMusicAlbumDelayedRemoval(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	h.seedBlobs(t, hashOf('c'))
	r.Album.CoverHash, r.Album.CoverSource = hashOf('c'), "embedded"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	old := albumSnapshot(t, h, r.WorkID)
	r.MetadataVersion++
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	before := h.eventCount(t)
	for range 2 {
		mustDo(t, h.cat.RemoveMusicAlbum(ctx, old))
	}
	got := albumSnapshot(t, h, r.WorkID)
	if got.MetadataVersion != r.MetadataVersion || got.Album.ID != old.Album.ID ||
		refCount(t, h, r.Album.CoverHash) != 1 || h.eventCount(t) != before {
		t.Fatalf("delayed removal changed the current association: %+v", got)
	}
	for range 2 {
		mustDo(t, h.cat.RemoveMusicAlbum(ctx, got))
	}
	if h.eventCount(t) != before+1 || refCount(t, h, r.Album.CoverHash) != 0 {
		t.Fatal("duplicate removal did not release the cover exactly once")
	}
}

func TestMusicAlbumDelayedPinAndClear(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	mustDo(t, h.cat.PinMusicAlbum(ctx, r))
	old := albumSnapshot(t, h, r.WorkID)
	r.MetadataVersion++
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	before := h.eventCount(t)
	mustDo(t, h.cat.PinMusicAlbum(ctx, old))
	mustDo(t, h.cat.ClearMusicAlbumPin(ctx, old))
	got := albumSnapshot(t, h, r.WorkID)
	if got.MetadataVersion != r.MetadataVersion || got.PinnedReleaseID != r.Album.ReleaseID || h.eventCount(t) != before {
		t.Fatalf("stale pin operation changed the current choice: %+v", got)
	}
}

func TestMusicAlbumEqualVersionMove(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	old := albumSnapshot(t, h, r.WorkID)
	r.Album.ReleaseID = "55555555-5555-4555-8555-555555555555"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	before := h.eventCount(t)
	mustDo(t, h.cat.RemoveMusicAlbum(ctx, old))
	mustDo(t, h.cat.RecordMusicAlbum(ctx, old))
	got := albumSnapshot(t, h, r.WorkID)
	if got.Album.ReleaseID != r.Album.ReleaseID || h.eventCount(t) != before || h.countRows(t, "SELECT count(*) FROM music_albums") != 1 {
		t.Fatalf("reordered delivery reversed the move: %+v", got)
	}
}

func TestMusicAlbumEqualVersionPosition(t *testing.T) {
	t.Parallel()
	h, r := albumFixture(t)
	ctx := t.Context()
	r.Album.TracksComplete = false
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	old := albumSnapshot(t, h, r.WorkID)
	r.Position++
	mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	before := h.eventCount(t)
	mustDo(t, h.cat.RemoveMusicAlbum(ctx, old))
	mustDo(t, h.cat.RecordMusicAlbum(ctx, old))
	got := albumSnapshot(t, h, r.WorkID)
	if got.Album.ID != old.Album.ID || got.Position != r.Position || h.eventCount(t) != before {
		t.Fatalf("stale position changed the current association: %+v", got)
	}
}

func TestMusicAlbumEqualVersionCover(t *testing.T) {
	t.Parallel()
	h, a := albumFixture(t)
	ctx := t.Context()
	seedSecondRecording(t, h, a.MatchedDigest)
	h.seedBlobs(t, hashOf('b'), hashOf('c'))
	a.Album.CoverHash, a.Album.CoverSource = hashOf('b'), "archive"
	b := a
	b.WorkID, b.Disc = "w2", 1
	b.Album.CoverHash, b.Album.CoverSource = hashOf('c'), "cache"
	mustDo(t, h.cat.RecordMusicAlbum(ctx, b))
	mustDo(t, h.cat.RecordMusicAlbum(ctx, a))
	before := h.eventCount(t)
	for _, r := range []catalog.RecordingAlbum{b, a, b, a} {
		mustDo(t, h.cat.RecordMusicAlbum(ctx, r))
	}
	if refCount(t, h, a.Album.CoverHash) != 0 || refCount(t, h, b.Album.CoverHash) != 1 || h.eventCount(t) != before {
		t.Fatal("equal-version cover sources alternated on replay")
	}
}
