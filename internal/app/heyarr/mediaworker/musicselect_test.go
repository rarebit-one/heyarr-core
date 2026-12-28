package mediaworker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/cas"
	"github.com/rarebit-one/heyarr-core/fabric/storagefabric/integrity"
	"github.com/rarebit-one/heyarr-core/internal/api/blobs"
	"github.com/rarebit-one/heyarr-core/internal/domain/acquisition"
	"github.com/rarebit-one/heyarr-core/internal/domain/ingest"
	"github.com/rarebit-one/heyarr-core/internal/events"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/persistence/backup"
	"github.com/rarebit-one/heyarr-core/internal/persistence/catalog"
	"github.com/rarebit-one/heyarr-core/internal/persistence/sqlite"
	"github.com/rarebit-one/heyarr-core/internal/providers"
	"github.com/rarebit-one/heyarr-core/internal/providers/httpjson"
	"github.com/rarebit-one/heyarr-core/internal/providers/musicbrainz"
	"github.com/rarebit-one/heyarr-core/internal/worker"
	"github.com/rarebit-one/void-which-binds-go/hashing"
)

func TestSelectMusicArtifactChoosesUniqueTaggedFile(t *testing.T) {
	h := newIngestHarness(t)
	bin := t.TempDir()
	script := `#!/bin/sh
 for x do :; done
 read x < "$x"
 case "$x" in
  correct) printf '%s' '{"format":{"tags":{"artist":"Van Halen","title":"Jump"}}}' ;;
  wrong) printf '%s' '{"format":{"tags":{"artist":"Other","title":"Jump"}}}' ;;
  *) exit 1 ;;
 esac
 `
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path1 := filepath.Join(h.downloads, "1.flac")
	path2 := filepath.Join(h.downloads, "2.flac")
	pathLive := filepath.Join(h.downloads, "3 Jump Live.flac")
	for path, content := range map[string]string{path1: "wrong\n", path2: "correct\n", pathLive: "correct\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	batch := verifiedTransfer{contentType: "music", pack: true, artifacts: []artifact{{Path: path1, RelPath: "1.flac"}, {Path: path2, RelPath: "2.flac"}, {Path: pathLive, RelPath: "3 Jump Live.flac"}}}
	selected, err := selectMusicArtifact(context.Background(), h.pipeline, batch, "Jump", "Van Halen")
	if err != nil {
		t.Fatal(err)
	}
	if len(selected.artifacts) != 1 || selected.artifacts[0].Path != path2 || selected.artifacts[0].expectedBlobHash == "" {
		t.Fatalf("selection %+v", selected)
	}
	if err := os.WriteFile(path2, []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = h.pipeline.Ingest(context.Background(), ingest.Request{RootID: "root1", SourcePath: path2, RelPath: "2.flac", ExpectedBlobHash: selected.artifacts[0].expectedBlobHash})
	if err == nil || !strings.Contains(err.Error(), "changed after inspection") {
		t.Fatalf("source replacement was not rejected: %v", err)
	}
}

const killedProbe = "#!/bin/sh\nkill -KILL $$\n"

func TestRecordingRequestSearchAndPackIngest(t *testing.T) {
	ingestMatchedRecording(t)
}

func ingestMatchedRecording(t *testing.T) (*ingestHarness, string) {
	t.Helper()
	h := newIngestHarness(t)
	bin := t.TempDir()
	script := `#!/bin/sh
 for x do :; done
 read x < "$x"
 case "$x" in
  correct) printf '%s' '{"format":{"tags":{"artist":"Van Halen","title":"Jump"}}}' ;;
  wrong) printf '%s' '{"format":{"tags":{"artist":"Other","title":"Jump"}}}' ;;
  *) exit 1 ;;
 esac
 `
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	h.exec(t, `UPDATE works SET content_type='music', work_key='music-recording:11111111-1111-4111-8111-111111111111', title='Jump', attributes='{"artist":"Van Halen","recording_id":"11111111-1111-4111-8111-111111111111"}' WHERE id='w1'`)
	h.exec(t, `UPDATE libraries SET content_type='music' WHERE id='lib1'`)
	candidate := offer("good", 2160, "hevc")
	candidate.Title = "Van Halen - Greatest Hits 1996"
	h.fake.Offer("Jump", candidate)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	if got := h.state(t).Name(); got != "SELECTED" {
		t.Fatalf("state %s", got)
	}
	pack := filepath.Join(h.downloads, "album")
	if err := os.MkdirAll(pack, 0o755); err != nil {
		t.Fatal(err)
	}
	for filename, data := range map[string]string{"01.flac": "wrong\n", "02.flac": "correct\n"} {
		if err := os.WriteFile(filepath.Join(pack, filename), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if _, err := h.cat.RecordAcquisition(ctx, catalog.Acquisition{ID: NewAcquisitionID(), DesiredItemID: h.want, Provider: "fake", ExternalID: "x", ExternalName: "album", RemotePath: pack, LocalPath: pack}); err != nil {
		t.Fatal(err)
	}
	for _, tr := range []acquisition.Transition{acquisition.TransitionQueue, acquisition.TransitionStartDownload, acquisition.TransitionDownloaded} {
		if _, err := h.cat.AdvanceAcquisition(ctx, h.want, tr, ""); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("killed probe leaves release retryable", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(killedProbe), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		if err := h.ingest(t); !errors.Is(err, jobs.ErrTransient) || !strings.Contains(err.Error(), syscall.SIGKILL.String()) {
			t.Fatalf("expected transient probe failure, got %v", err)
		}
		if blocked, err := h.cat.BlockedFor(t.Context(), h.want); err != nil || len(blocked) != 0 {
			t.Fatalf("blocked releases after probe failure: %v, err %v", blocked, err)
		}
	})
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	var matched, method string
	if err := h.db.Reader().QueryRow(`SELECT json_extract(attributes,'$.metadata_matched_blob'),json_extract(attributes,'$.match_method') FROM works WHERE id='w1'`).Scan(&matched, &method); err != nil {
		t.Fatal(err)
	}
	if matched == "" || method != "embedded_tags" {
		t.Fatalf("metadata evidence %q %q", matched, method)
	}
	if n := h.count(t, `SELECT count(*) FROM assets a JOIN editions e ON e.id=a.edition_id WHERE e.work_id='w1' AND a.role='primary' AND a.blob_hash=?`, matched); n != 1 {
		t.Fatalf("matching primary count %d", n)
	}
	if n := h.count(t, `SELECT count(*) FROM assets a JOIN editions e ON e.id=a.edition_id WHERE e.work_id='w1' AND a.role='primary'`); n != 1 {
		t.Fatalf("pack exposed %d tracks", n)
	}
	return h, matched
}

func TestMusicIngestRefusesCorruptDeduplicatedBlob(t *testing.T) {
	h := newIngestHarness(t)
	path := filepath.Join(h.downloads, "audio.flac")
	if err := os.WriteFile(path, []byte("original bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := store.Link(context.Background(), path, cas.Copy)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.LocalPath(context.Background(), blob.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stored, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("corrupt bytes!"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = h.pipeline.Ingest(context.Background(), ingest.Request{RootID: "root1", SourcePath: path, RelPath: "audio.flac", ExpectedBlobHash: blob.Hash.String()})
	if err == nil || !strings.Contains(err.Error(), "stored bytes differ") {
		t.Fatalf("corrupt incumbent accepted: %v", err)
	}
	data, err := os.ReadFile(stored)
	if err != nil || string(data) != "corrupt bytes!" {
		t.Fatalf("corrupt incumbent was modified: %q %v", data, err)
	}
}

func TestMusicInspectionRejectsStageMutationAndBadAudio(t *testing.T) {
	bin := t.TempDir()
	probe := filepath.Join(bin, "ffprobe")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	path := filepath.Join(t.TempDir(), "audio.flac")
	if err := os.WriteFile(path, []byte("music"), 0o600); err != nil {
		t.Fatal(err)
	}
	mutation := `#!/bin/sh
for x do :; done
printf bad > "$x"
printf '%s' '{"format":{"tags":{"artist":"Van Halen","title":"Jump"}}}'
`
	if err := os.WriteFile(probe, []byte(mutation), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := inspectMusicMetadata(context.Background(), t.TempDir(), path)
	if err == nil || !strings.Contains(err.Error(), "staged bytes changed") {
		t.Fatalf("mutation not rejected: %v", err)
	}
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = inspectMusicMetadata(context.Background(), t.TempDir(), path)
	if !errors.Is(err, errMusicMatch) {
		t.Fatalf("bad audio should be inconclusive: %v", err)
	}
	if err := os.WriteFile(probe, []byte(killedProbe), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = inspectMusicMetadata(context.Background(), t.TempDir(), path)
	if err == nil || errors.Is(err, errMusicMatch) || !strings.Contains(err.Error(), syscall.SIGKILL.String()) {
		t.Fatalf("expected retryable error naming SIGKILL, got %v", err)
	}
	if err := os.Remove(probe); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	_, _, err = inspectMusicMetadata(context.Background(), t.TempDir(), path)
	if err == nil || errors.Is(err, errMusicMatch) {
		t.Fatalf("missing ffprobe should be retryable: %v", err)
	}
}

func TestMusicIngestRefusesDeduplicatedHardlink(t *testing.T) {
	h := newIngestHarness(t)
	path := filepath.Join(h.downloads, "audio.flac")
	if err := os.WriteFile(path, []byte("audio bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := store.Link(context.Background(), path, cas.Hardlink)
	if err != nil {
		t.Fatal(err)
	}
	req := ingest.Request{RootID: "root1", SourcePath: path, RelPath: "audio.flac", ExpectedBlobHash: blob.Hash.String()}
	_, err = h.pipeline.Ingest(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "cannot establish private blob") {
		t.Fatalf("shared hardlink accepted: %v", err)
	}
}

func TestMusicIngestResumesPrivateDeduplicatedBlob(t *testing.T) {
	h := newIngestHarness(t)
	path := filepath.Join(h.downloads, "audio.flac")
	if err := os.WriteFile(path, []byte("audio bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash, _, err := hashing.HashFile(path)
	if err != nil {
		t.Fatal(err)
	}
	req := ingest.Request{RootID: "root1", SourcePath: path, RelPath: "audio.flac", ExpectedBlobHash: hash.String()}
	first, err := h.pipeline.Ingest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	second, err := h.pipeline.Ingest(context.Background(), req)
	if err != nil || first.AssetID != second.AssetID {
		t.Fatalf("resume did not converge: first=%+v second=%+v err=%v", first, second, err)
	}
}

func TestMusicSharedBlobFailsLocallyWithoutBlockingCandidate(t *testing.T) {
	h := newIngestHarness(t)
	bin := t.TempDir()
	script := `#!/bin/sh
printf '%s' '{"format":{"tags":{"artist":"Van Halen","title":"Jump"}}}'
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	h.exec(t, `UPDATE works SET content_type='music',work_key='music-recording:11111111-1111-4111-8111-111111111111',title='Jump',attributes='{"artist":"Van Halen","recording_id":"11111111-1111-4111-8111-111111111111"}' WHERE id='w1'`)
	h.exec(t, `UPDATE libraries SET content_type='music' WHERE id='lib1'`)
	candidate := offer("good", 2160, "hevc")
	candidate.Title = "Van Halen - Jump 1984"
	h.fake.Offer("Jump", candidate)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.downloads, "track.flac")
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Link(context.Background(), path, cas.Hardlink); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := h.cat.RecordAcquisition(ctx, catalog.Acquisition{ID: NewAcquisitionID(), DesiredItemID: h.want, Provider: "fake", ExternalID: "x", ExternalName: "track", RemotePath: path, LocalPath: path}); err != nil {
		t.Fatal(err)
	}
	for _, tr := range []acquisition.Transition{acquisition.TransitionQueue, acquisition.TransitionStartDownload, acquisition.TransitionDownloaded} {
		if _, err := h.cat.AdvanceAcquisition(ctx, h.want, tr, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	rec, err := h.cat.Acquisition(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State.Phase != acquisition.PhaseIdle || !strings.Contains(rec.Detail, "local music storage needs repair") {
		t.Fatalf("unexpected acquisition state: %+v", rec)
	}
	blocked, err := h.cat.BlockedKeys(ctx, h.want)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("local fault blocked release: %v %v", blocked, err)
	}
	held, err := h.cat.AcquisitionRepairHeld(ctx, h.want)
	if err != nil || !held {
		t.Fatalf("repair hold missing: %v %v", held, err)
	}
	if _, err := h.cat.BlockRelease(ctx, catalog.BlockedRelease{DesiredItemID: h.want, Provider: "fake", CandidateID: "good", Reason: catalog.BlockGrabFailed}); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("held want allowed blocking: %v", err)
	}
	if err := h.cat.DropAcquisition(ctx, h.want); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("held want allowed transfer drop: %v", err)
	}
	if _, err := h.cat.BlockTransferRelease(ctx, h.want, "fake", "x", []acquisition.Phase{acquisition.PhaseIdle}, "stale poll", catalog.BlockGrabFailed); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("stale poll blocked held transfer: %v", err)
	}
	if _, err := h.cat.DropAcquisitionOf(ctx, h.want, "fake", "x"); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("stale poll dropped held transfer: %v", err)
	}
	if _, err := h.cat.RecordAcquisition(ctx, catalog.Acquisition{DesiredItemID: h.want, Provider: "fake", ExternalID: "stale"}); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("stale poll replaced held transfer: %v", err)
	}
	if _, err := h.cat.RecordSearch(ctx, h.want, nil, acquisition.Incumbent{}); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("stale search altered held candidates: %v", err)
	}
	if _, err := h.cat.AdvanceAcquisition(ctx, h.want, acquisition.TransitionAdopt, "stale adoption"); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("stale adoption bypassed hold: %v", err)
	}
	if _, err := h.cat.SelectByHand(ctx, h.want, "good", false); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("manual selection bypassed hold: %v", err)
	}
	if _, err := h.cat.RecordDirectRelease(ctx, h.want, offer("direct", 2160, "hevc")); !errors.Is(err, catalog.ErrRepairHold) {
		t.Fatalf("direct release bypassed hold: %v", err)
	}
	due, err := h.cat.DueSearches(ctx, time.Now().Add(365*24*time.Hour), 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.DesiredItemID == h.want {
			t.Fatal("held want remained due for automatic search")
		}
	}
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	after, err := h.cat.Acquisition(ctx, h.want)
	if err != nil || after.Detail != rec.Detail {
		t.Fatalf("queued search erased repair detail: %+v %v", after, err)
	}
	changed, err := h.cat.RetryHeldIngest(ctx, h.want)
	if err != nil || !changed {
		t.Fatalf("manual retry failed: %v %v", changed, err)
	}
	after, err = h.cat.Acquisition(ctx, h.want)
	if err != nil || after.State.Phase != acquisition.PhaseVerifying {
		t.Fatalf("retry did not restore verifying: %+v %v", after, err)
	}
	held, err = h.cat.AcquisitionRepairHeld(ctx, h.want)
	if err != nil || held {
		t.Fatalf("retry did not clear hold: %v %v", held, err)
	}
}

func TestMusicCorruptionQueuesKnownBlobAndFlagsUntracked(t *testing.T) {
	h := newIngestHarness(t)
	ctx := context.Background()
	hash := "blake3:" + strings.Repeat("a", 64)
	detail, err := queueMusicIntegrityCheck(ctx, h.cat, h.queue, hash)
	if err != nil || !strings.Contains(detail, "untracked") {
		t.Fatalf("untracked result: %q %v", detail, err)
	}
	if n := h.count(t, `SELECT count(*) FROM jobs WHERE type='verify_blob'`); n != 0 {
		t.Fatalf("queued %d untracked jobs", n)
	}
	h.exec(t, `INSERT INTO blobs (hash,size,first_seen_at) VALUES (?,1,?)`, hash, time.Now().UTC().Format(time.RFC3339Nano))
	for i := 0; i < 2; i++ {
		detail, err = queueMusicIntegrityCheck(ctx, h.cat, h.queue, hash)
		if err != nil || !strings.Contains(detail, "verification queued") {
			t.Fatalf("tracked result: %q %v", detail, err)
		}
	}
	if n := h.count(t, `SELECT count(*) FROM jobs WHERE type='verify_blob'`); n != 1 {
		t.Fatalf("expected one deduplicated verify job, got %d", n)
	}
}

func TestMusicCorruptTrackedBlobQueuesIntegrityWithoutBlocking(t *testing.T) {
	h := newIngestHarness(t)
	bin := t.TempDir()
	script := `#!/bin/sh
printf '%s' '{"format":{"tags":{"artist":"Van Halen","title":"Jump"}}}'
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	h.exec(t, `UPDATE works SET content_type='music',work_key='music-recording:11111111-1111-4111-8111-111111111111',title='Jump',attributes='{"artist":"Van Halen","recording_id":"11111111-1111-4111-8111-111111111111"}' WHERE id='w1'`)
	h.exec(t, `UPDATE libraries SET content_type='music' WHERE id='lib1'`)
	candidate := offer("good", 2160, "hevc")
	candidate.Title = "Van Halen - Jump 1984"
	h.fake.Offer("Jump", candidate)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.downloads, "track.flac")
	if err := os.WriteFile(path, []byte("good-audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	blob, err := store.Link(context.Background(), path, cas.Copy)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.LocalPath(context.Background(), blob.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stored, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stored, []byte("bad--audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.exec(t, `INSERT INTO blobs (hash,size,first_seen_at) VALUES (?,10,?)`, blob.Hash.String(), time.Now().UTC().Format(time.RFC3339Nano))
	ctx := context.Background()
	if _, err := h.cat.RecordAcquisition(ctx, catalog.Acquisition{ID: NewAcquisitionID(), DesiredItemID: h.want, Provider: "fake", ExternalID: "x", ExternalName: "track", RemotePath: path, LocalPath: path}); err != nil {
		t.Fatal(err)
	}
	for _, tr := range []acquisition.Transition{acquisition.TransitionQueue, acquisition.TransitionStartDownload, acquisition.TransitionDownloaded} {
		if _, err := h.cat.AdvanceAcquisition(ctx, h.want, tr, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	rec, err := h.cat.Acquisition(ctx, h.want)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State.Phase != acquisition.PhaseIdle || !strings.Contains(rec.Detail, "integrity verification queued") {
		t.Fatalf("unexpected acquisition state: %+v", rec)
	}
	if n := h.count(t, `SELECT count(*) FROM jobs WHERE type='verify_blob'`); n != 1 {
		t.Fatalf("expected verify job, got %d", n)
	}
	blocked, err := h.cat.BlockedKeys(ctx, h.want)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("corruption blocked release: %v %v", blocked, err)
	}
}

type albumTransport func(*http.Request) (*http.Response, error)

func (f albumTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAlbumResolution(t *testing.T) {
	h, digest := ingestMatchedRecording(t)
	ctx := t.Context()
	const id = "11111111-1111-4111-8111-111111111111"
	const first = "22222222-2222-4222-8222-222222222222"
	const other = "33333333-3333-4333-8333-333333333333"
	const group = "44444444-4444-4444-8444-444444444444"
	const studio = `{"id":"` + first + `","title":"A","artist-credit":[{"name":"C"}],"date":"2000","status":"Official","release-group":{"id":"` + group + `","primary-type":"Album"},"media":[{"position":2,"track-count":8,"tracks":[{"position":3}]}]}`
	const tagged = `{"id":"` + other + `","title":"B","date":"2001","status":"Official","release-group":{"primary-type":"Album"}}`
	const compilation = `{"id":"` + other + `","title":"A","artist-credit":[{"name":"C"}],"date":"1990","release-group":{"primary-type":"Album","secondary-types":["Compilation"]}}`
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	if err != nil {
		t.Fatal(err)
	}
	claim := func() jobs.Job {
		j, err := h.queue.Claim(ctx, jobs.ClaimOptions{Owner: "test", Types: []string{catalog.AlbumJobType}})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	job := claim()
	var source string
	if err := h.db.Reader().QueryRow("SELECT id FROM assets WHERE blob_hash=? AND role='primary'", digest).Scan(&source); err != nil {
		t.Fatal(err)
	}
	ev := catalog.AlbumEvidence{WorkID: "w1", MatchedDigest: digest, SourceAssetID: source}
	year := 2020
	if err := h.cat.SetAlbumOverride(ctx, ev, 0, catalog.AlbumDisplay{Year: &year}); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, name), data, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write("ffprobe", []byte("#!/bin/sh\nprintf '%s' \"$PROBE\"\n"))
	write("ffmpeg", []byte("#!/bin/sh\ncat \"$ART\"\n"))
	t.Setenv("ART", filepath.Join(bin, "art"))
	png := makePNG(t)
	embedded := hashOf(t, png)
	jpeg := makeJPEG(t)
	remote := hashOf(t, jpeg)
	expectedID := id
	var response string
	var failure error
	var cancelCaller context.CancelFunc
	var status, calls, slots int
	// The limiter reads this clock once per slot. Advance past the
	// interval so even repeated requests never sleep in the test.
	client, err := musicbrainz.New(musicbrainz.Options{
		Name: "test", Now: func() time.Time { slots++; return time.Unix(int64(slots)*2, 0) },
		HTTPClient: &http.Client{Transport: albumTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if expectedID == "" {
				if !strings.HasSuffix(req.URL.Path, "/release/") {
					t.Errorf("expected ordinary enrichment, got %s", req.URL.Path)
				}
			} else if !strings.HasSuffix(req.URL.Path, "/recording/"+expectedID) {
				t.Errorf("unexpected path %s", req.URL.Path)
			}
			if cancelCaller != nil {
				cancelCaller()
				return nil, context.DeadlineExceeded
			}
			if failure != nil {
				return nil, failure
			}
			return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"900"}}, Body: io.NopCloser(strings.NewReader(`{"id":"` + expectedID + `","releases":[` + response + `]}`))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := &scriptedFetcher{bodies: map[string]string{musicbrainz.RecordingAlbum{ID: first}.FrontCover().Reveal(): string(jpeg)}}
	r := albumResolver{cat: h.cat, store: store, client: client, fetcher: fetcher}
	// A second held Work enters through the backfill, using the same handler.
	h.exec(t, `INSERT INTO works(id,content_type,work_key,title,sort_title,attributes,created_at,updated_at)
 SELECT 'w2',content_type,?,title,sort_title,attributes,created_at,updated_at FROM works WHERE id='w1'`, "music-recording:"+group)
	h.exec(t, `INSERT INTO editions(id,work_id,label,edition_type,language,attributes,created_at)
 SELECT 'e2','w2',label,edition_type,language,attributes,created_at FROM editions WHERE work_id='w1'`)
	h.exec(t, `INSERT INTO assets(id,edition_id,source_class,blob_hash,role,created_at,updated_at)
 SELECT 'a2','e2',source_class,blob_hash,role,created_at,updated_at FROM assets WHERE id=?`, source)
	if err := h.cat.BackfillAlbums(ctx); err != nil {
		t.Fatal(err)
	}
	backfill := claim()
	t.Run("interrupted probe", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(killedProbe), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir)
		for range 2 {
			if err := r.handle(ctx, job); !errors.Is(err, jobs.ErrTransient) {
				t.Fatalf("probe failure: %v", err)
			}
		}
		rows, err := h.cat.AlbumCandidates(ctx, "w1")
		if err != nil || calls != 0 || len(rows) != 1 || rows[0].Resolution != "unresolved" || rows[0].AuthoritativeNegative || !strings.Contains(rows[0].Provenance, "probe_failed") {
			t.Fatalf("interrupted probe: calls=%d candidates=%+v err=%v", calls, rows, err)
		}
	})
	const tags = `{"album":"B","album_artist":"C","MUSICBRAINZ_ALBUMID":"` + other + `","date":"2002","track":"4/9","disc":"1"}`
	const stream = `, "streams":[{"index":1,"disposition":{"attached_pic":1},"tags":{"comment":"Cover (front)"}}]`
	// AlbumCandidates includes history in result-key order. Keep each
	// assertion local to one case, including both attempts of its replay.
	resetCandidates := func(t *testing.T) {
		t.Helper()
		h.exec(t, "DELETE FROM music_album_candidates WHERE work_id='w1'")
	}
	t.Run("cancelled parent", func(t *testing.T) {
		resetCandidates(t)
		t.Setenv("PROBE", "{}")
		jobCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		cancelCaller = cancel
		defer func() { cancelCaller = nil }()
		err := r.handle(jobCtx, job)
		if !errors.Is(err, jobs.ErrTransient) || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "lookup=cancelled") {
			t.Fatalf("cancelled lookup: %v", err)
		}
		if h.count(t, "SELECT count(*) FROM music_album_candidates") != 0 {
			t.Fatal("cancelled job wrote evidence")
		}
	})
	for _, tc := range []struct {
		name, metadata, streams, releases, want string
		code                                    int
		fail                                    error
	}{
		{"embedded", tags, stream, studio + "," + tagged, "embedded_cover=usable", 200, nil},
		{"compilation", strings.Replace(tags, `"B"`, `"A"`, 1), stream, compilation + "," + studio, "tags=rejected", 200, nil},
		{"flagged", `{"album":"A","album_artist":"C","compilation":"1"}`, "", compilation + "," + studio, "embedded_cover=missing tags=rejected", 200, nil},
		{"partial", `{"date":"2003","track":"2/7"}`, "", "", "lookup=timeout", 200, context.DeadlineExceeded},
		{"malformed", "{}", stream, studio, "embedded_cover=malformed", 200, nil},
		{"missing", "{}", "", studio, "embedded_cover=missing archive_cover=usable lookup=matched", 200, nil},
		{"oversized", "{}", stream, studio, "embedded_cover=oversized", 200, nil},
		{"miss", "{}", "", "", "lookup=miss", 200, nil},
		{"error", "{}", "", "", "lookup=server_error", 503, nil},
		{"remote timeout", "{}", "", "", "lookup=timeout", 408, nil},
		{"refused", "{}", "", "", "lookup=refused", 200, syscall.ECONNREFUSED},
		{"reset", "{}", "", "", "lookup=reset", 200, syscall.ECONNRESET},
		{"cancelled", "{}", "", "", "lookup=cancelled", 200, context.Canceled},
		{"rate limited", "{}", "", "", "lookup=rate_limited", 429, nil},
		{"recording 404", "{}", "", "", "lookup=client_error", 404, nil},
		{"transport timeout", "{}", "", "", "lookup=timeout", 200, syscall.ETIMEDOUT},
		{"timeout", "{}", "", "", "lookup=timeout", 200, context.DeadlineExceeded},
		{"provisional", tags, stream, "", "embedded_cover=usable lookup=miss", 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetCandidates(t)
			data := png
			switch tc.name {
			case "malformed":
				data = []byte("invalid")
			case "oversized":
				data = bigPNG()
			}
			write("art", data)
			t.Setenv("PROBE", `{"format":{"tags":`+tc.metadata+`}`+tc.streams+`}`)
			response, status, failure = tc.releases, tc.code, tc.fail
			fetcher.fetched = nil
			run := func() error {
				err := r.handle(ctx, job)
				if errors.Is(err, jobs.ErrTransient) != (failure != nil || status != 200) || err != nil && !errors.Is(err, jobs.ErrTransient) {
					t.Fatalf("handler: %v", err)
				}
				return err
			}
			_ = run()
			before := h.count(t, "SELECT count(*) FROM events")
			if tc.name == "compilation" || tc.name == "flagged" {
				response = studio + "," + compilation
			}
			jobErr := run()
			if h.count(t, "SELECT count(*) FROM events") != before {
				t.Fatal("duplicate event")
			}
			if tc.code == 503 {
				if err := h.queue.Fail(ctx, job.ID, "test", jobErr); err != nil {
					t.Fatal(err)
				}
				retry, err := h.queue.Get(ctx, job.ID)
				if err != nil || retry.RunAfter.Before(job.RunAfter.Add(900*time.Second)) {
					t.Fatalf("Retry-After ignored: %+v %v", retry, err)
				}
			}
			rows, err := h.cat.AlbumCandidates(ctx, "w1")
			if err != nil {
				t.Fatal(err)
			}
			for _, a := range rows {
				if jobErr != nil && (a.AuthoritativeNegative || strings.Contains(a.Provenance, "archive_cover=unavailable")) {
					t.Fatalf("transient failure recorded as definitive: %+v", a)
				}
			}
			for _, a := range rows {
				if !strings.Contains(a.Provenance, tc.want) {
					continue
				}
				if a.AlbumEvidence != ev || a.MetadataVersion != catalog.AlbumMetadataVersion {
					t.Fatalf("evidence %+v", a)
				}
				switch {
				case tc.name == "partial":
					if a.SourceKind != "embedded" {
						continue
					}
					if a.Resolution != "provisional" || a.Year != 2003 || a.Position != 2 || a.TotalTracks != 7 {
						t.Fatalf("partial %+v", a)
					}
				case tc.name == "provisional":
					if a.SourceKind != "embedded" {
						continue
					}
					if a.Resolution != "provisional" || a.CoverHash != embedded || a.AlbumName != "B" {
						t.Fatalf("provisional %+v", a)
					}
				case tc.name == "embedded":
					if a.SourceKind != "embedded" || a.AlbumName != "B" || a.Year != 2002 || a.ReleaseID != other || a.Position != 4 || a.TotalTracks != 9 || a.CoverHash != embedded || len(fetcher.fetched) != 0 {
						t.Fatalf("embedded %+v", a)
					}
				case tc.releases == "":
					if a.SourceKind != "exact_recording" {
						continue
					}
					if a.Resolution != "unresolved" || a.AuthoritativeNegative != (tc.name == "miss") {
						t.Fatalf("miss %+v", a)
					}
				default:
					if a.SourceKind != "exact_recording" || a.AlbumName != "A" || a.Year != 2000 || a.ReleaseID != first || a.ReleaseGroupID != group || a.Disc != 2 || a.Position != 3 || a.TotalTracks != 8 || a.CoverHash != remote {
						t.Fatalf("lookup %+v", a)
					}
				}
				return
			}
			t.Fatalf("missing %s in %+v", tc.want, rows)
		})
	}
	for _, tc := range []struct {
		name  string
		err   error
		want  string
		retry bool
	}{
		{"404", &httpjson.Error{Status: 404}, "unavailable", false},
		{"408", &httpjson.Error{Status: 408}, "timeout", true},
		{"429", &httpjson.Error{Status: 429}, "rate_limited", true},
		{"503", &httpjson.Error{Status: 503}, "server_error", true},
		{"redirect", &httpjson.Error{Status: 302}, "error", true},
		{"timeout", context.DeadlineExceeded, "timeout", true},
		{"transport timeout", syscall.ETIMEDOUT, "timeout", true},
		{"refused", syscall.ECONNREFUSED, "refused", true},
		{"reset", syscall.ECONNRESET, "reset", true},
		{"cancelled", context.Canceled, "cancelled", true},
	} {
		t.Run("cover "+tc.name, func(t *testing.T) {
			resetCandidates(t)
			t.Setenv("PROBE", "{}")
			response, status, failure = studio, http.StatusOK, nil
			fetcher.err = tc.err
			defer func() { fetcher.err = nil }()
			err := r.handle(ctx, job)
			if tc.retry && (!errors.Is(err, jobs.ErrTransient) || !errors.Is(err, tc.err)) || !tc.retry && err != nil {
				t.Fatalf("cover: %v", err)
			}
			rows, err := h.cat.AlbumCandidates(ctx, "w1")
			if err != nil || len(rows) != 1 || rows[0].Resolution != "resolved" || rows[0].AuthoritativeNegative || rows[0].CoverHash != "" ||
				rows[0].Provenance != "embedded_cover=missing archive_cover="+tc.want+" lookup=matched" {
				t.Fatalf("cover candidates: %+v, %v", rows, err)
			}
		})
	}

	t.Run("cover parent deadline", func(t *testing.T) {
		expired, cancel := context.WithDeadline(ctx, time.Unix(0, 0))
		defer cancel()
		fetcher.err = context.DeadlineExceeded
		defer func() { fetcher.err = nil }()
		_, class, err := r.front(expired, musicbrainz.RecordingAlbum{ID: first})
		if err == nil || class != "cancelled" {
			t.Fatalf("parent deadline: %s, %v", class, err)
		}
	})

	// Seed both private covers even when a single subtest is selected.
	resetCandidates(t)
	write("art", png)
	response, status, failure = studio+","+tagged, http.StatusOK, nil
	for _, probe := range []string{`{"format":{"tags":` + tags + `}` + stream + `}`, "{}"} {
		t.Setenv("PROBE", probe)
		if err := r.handle(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	o, err := h.cat.AlbumOverride(ctx, "w1")
	if err != nil || o.Revision != 1 || o.Year == nil || *o.Year != year {
		t.Fatalf("override %+v, %v", o, err)
	}
	if calls != slots {
		t.Fatalf("match requests %d, limiter slots %d", calls, slots)
	}
	checkAlbumCoverIsolation(t, store, digest, embedded, remote)
	checkAlbumRecovery(t, h, store, digest, embedded, remote)

	// Both production registrations must consume slots on the injected
	// provider. Empty results keep artwork requests out of this check.
	registry := providers.New(nil)
	if err := registry.Register(client); err != nil {
		t.Fatal(err)
	}
	reg := worker.NewRegistry()
	registerProviderJobs(reg, workerDeps{providers: registry, cat: h.cat, store: store, log: slog.New(slog.DiscardHandler)})
	h.exec(t, `INSERT INTO works(id,content_type,work_key,title,sort_title,attributes,created_at,updated_at)
 SELECT 'w3',content_type,'music:album','A','A','{}',created_at,updated_at FROM works WHERE id='w1'`)
	t.Setenv("PROBE", "{}")
	status, failure, response = http.StatusOK, nil, ""
	for _, tc := range []struct {
		job       jobs.Job
		recording string
	}{
		{job, id},
		{jobs.Job{Type: acquisition.EnrichWorkJobType, Payload: []byte(`{"work_id":"w3"}`)}, ""},
		{backfill, group},
	} {
		entry, ok := reg.Lookup(tc.job.Type)
		if !ok {
			t.Fatalf("missing handler for %s", tc.job.Type)
		}
		expectedID = tc.recording
		before := slots
		if err := entry.Handler.Handle(ctx, tc.job); err != nil {
			t.Fatal(err)
		}
		if slots != before+1 || slots != calls {
			t.Fatalf("%s: requests %d, limiter slots %d (was %d)", tc.job.Type, calls, slots, before)
		}
	}
}

func checkAlbumCoverIsolation(t *testing.T, store *cas.FS, recording string, hashes ...string) {
	t.Helper()
	covers, err := cas.OpenFS(filepath.Join(store.Root(), "album-covers"))
	if err != nil {
		t.Fatal(err)
	}
	handler, err := blobs.New(blobs.Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	handler.Mount(router)
	check := func(hash string, want int) {
		t.Helper()
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(method, "/blobs/"+hash+"/content", nil))
			if w.Code != want {
				t.Fatalf("%s blob: got %d, want %d", method, w.Code, want)
			}
		}
	}
	check(recording, http.StatusOK)
	for _, hash := range hashes {
		if err := covers.Verify(t.Context(), parseBlob(t, hash)); err != nil {
			t.Fatal(err)
		}
		check(hash, http.StatusNotFound)
	}
}

func TestAlbumTieBreak(t *testing.T) {
	a := musicbrainz.RecordingAlbum{ID: "a", Title: "A", Date: "2000", Studio: true}
	b := a
	b.ID = "b"
	for _, rs := range [][]musicbrainz.RecordingAlbum{{a, b}, {b, a}} {
		if got, _ := chooseAlbum(albumTags{}, rs); got != a {
			t.Fatalf("tie %+v", got)
		}
	}
	tags := parseAlbumTags(map[string]string{"ALBUM": "B", "album artist": "C"})
	b.Title, b.Artist, b.Date = "B", "C", "2001"
	if got, keep := chooseAlbum(tags, []musicbrainz.RecordingAlbum{a, b}); got != b || !keep {
		t.Fatalf("album and artist %+v", got)
	}
	tags.compilation = true
	if got, keep := chooseAlbum(tags, []musicbrainz.RecordingAlbum{b, a}); got != a || keep {
		t.Fatalf("compilation flag %+v", got)
	}
	if got := checkAlbumArt(bigPNG()); got != "oversized" {
		t.Fatalf("pixel guard: %s", got)
	}
}

func checkAlbumRecovery(t *testing.T, h *ingestHarness, store *cas.FS, recording string, hashes ...string) {
	t.Helper()
	ctx := t.Context()
	collector, err := integrity.NewCollector(integrity.Options{Catalog: h.cat, Store: store})
	if err != nil {
		t.Fatal(err)
	}
	sweep, err := collector.Collect(ctx, integrity.CollectOptions{Apply: true})
	if err != nil || sweep.DryRun || sweep.Referenced == 0 {
		t.Fatalf("GC: %+v, %v", sweep, err)
	}
	checkAlbumCoverIsolation(t, store, recording, hashes...)
	for _, hash := range hashes {
		if h.count(t, `SELECT count(*) FROM blobs WHERE hash=?`, hash) != 0 ||
			h.count(t, `SELECT count(*) FROM events WHERE instr(payload,?) OR subject_id=?`, hash, hash) != 0 {
			t.Fatal("private digest entered ordinary catalog or event log")
		}
	}
	log, err := events.New(events.Options{Writer: h.db.Writer(), Reader: h.db.Reader()})
	if err != nil {
		t.Fatal(err)
	}
	self, err := h.cat.SelfPeer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	art, err := backup.Take(ctx, backup.TakeOptions{DB: h.db, Events: log, SourcePeerID: self, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "restored.db")
	if _, err := backup.Restore(ctx, art.Dir, path, backup.RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for range 2 {
		db, err := sqlite.Open(ctx, sqlite.Options{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		fresh, err := cas.OpenFS(root)
		if err != nil {
			t.Fatal(err)
		}
		if err := restoreAlbumCovers(ctx, db.Reader(), fresh); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		covers, err := cas.OpenFS(filepath.Join(root, "album-covers"))
		if err != nil {
			t.Fatal(err)
		}
		for _, hash := range hashes {
			key := parseBlob(t, hash)
			if err := covers.Verify(ctx, key); err != nil {
				t.Fatal(err)
			}
			if ok, err := fresh.Has(ctx, key); err != nil || ok {
				t.Fatalf("ordinary CAS after restore: %v, %v", ok, err)
			}
		}
	}
}

func TestEmbeddedEvidenceWithDifferentReleaseID(t *testing.T) {
	release := musicbrainz.RecordingAlbum{ID: "a", Title: "A", Artist: "C", Year: 2001, Position: 3, Studio: true}
	for name, facts := range map[string]catalog.AlbumCandidate{
		"title":    {AlbumName: "a", AlbumArtist: "D"},
		"artist":   {AlbumArtist: "c"},
		"position": {Position: 3},
		"date":     {Year: 2001},
	} {
		t.Run(name, func(t *testing.T) {
			facts.ReleaseID = "b"
			if _, keep := chooseAlbum(albumTags{facts: facts}, []musicbrainz.RecordingAlbum{release}); !keep {
				t.Fatal("discarded matching embedded evidence")
			}
		})
	}
}

func TestAlbumStalledErrorBody(t *testing.T) {
	for code, want := range map[int]string{429: "rate_limited", 503: "server_error"} {
		t.Run(want, func(t *testing.T) {
			client, server := net.Pipe()
			defer func() { _ = server.Close() }()
			defer func() { _ = client.Close() }()
			go func() {
				if _, err := http.ReadRequest(bufio.NewReader(server)); err != nil {
					return
				}
				// Leave the advertised body pending until the client closes.
				fmt.Fprintf(server, "HTTP/1.1 %d Error\r\nRetry-After: 90\r\nContent-Length: 1\r\n\r\n", code)
			}()
			transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
			lookup, err := musicbrainz.New(musicbrainz.Options{Name: "test", Endpoint: "http://" + client.LocalAddr().String(), HTTPClient: &http.Client{Transport: transport, Timeout: time.Second}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = lookup.RecordingAlbums(t.Context(), "11111111-1111-4111-8111-111111111111")
			var he *httpjson.Error
			if albumFailure(t.Context(), err, "error") != want || !errors.As(err, &he) || he.Status != code || he.RetryAfter != "90" {
				t.Fatalf("expected %s with retry header, got %v", want, err)
			}
		})
	}
}

func TestPrivateCoverWriteFailure(t *testing.T) {
	h, _ := ingestMatchedRecording(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	store, err := cas.OpenFS(filepath.Join(filepath.Dir(h.downloads), "cas"))
	check(err)
	data := makePNG(t)
	hash, _, err := hashing.HashReader(bytes.NewReader(data))
	check(err)
	// A self-referencing link forces Stat to fail even for privileged writers.
	hex := hash.Hex()
	dir := filepath.Join(store.Root(), "album-covers", "blobs", hashing.Algorithm, hex[:2], hex[2:4])
	check(os.MkdirAll(dir, 0o700))
	check(os.Symlink(hex, filepath.Join(dir, hex)))
	stream, err := events.New(events.Options{Writer: h.db.Writer(), Reader: h.db.Reader()})
	check(err)
	start, err := stream.Latest(ctx)
	check(err)
	run, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	var cause error
	var id string
	reg := worker.NewRegistry()
	reg.RegisterFunc(catalog.AlbumJobType, func(ctx context.Context, job jobs.Job) error {
		defer stop()
		id = job.ID
		cause = (albumResolver{store: store, cat: h.cat}).record(ctx, catalog.AlbumCandidate{}, data)
		return cause
	})
	var logs bytes.Buffer
	rt, err := worker.NewRuntime(worker.Config{Owner: "test", Slots: 1}, h.queue, reg, slog.New(slog.NewTextHandler(&logs, nil)))
	check(err)
	check(rt.Run(run))
	if cause == nil || cause.Error() != "writing private album cover failed" || !strings.Contains(logs.String(), "job failed") {
		t.Fatal("expected logged write failure")
	}
	job, err := h.queue.Get(ctx, id)
	check(err)
	evs, err := stream.Since(ctx, start, nil, 100)
	check(err)
	found := false
	for _, ev := range evs {
		if ev.Type == events.TypeJobFailed && ev.SubjectID == id {
			found = true
		}
	}
	if !found || job.LastError == "" {
		t.Fatal("missing persisted job failure")
	}
	raw, err := json.Marshal(evs)
	check(err)
	for name, value := range map[string]string{"error": cause.Error(), "job": job.LastError, "events": string(raw), "logs": logs.String()} {
		if strings.Contains(value, hex) {
			t.Errorf("private digest in %s", name)
		}
	}
}
