package mediacmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rarebit-one/heyarr-core/internal/cli"
	"github.com/rarebit-one/heyarr-core/internal/client"
	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
	"github.com/rarebit-one/heyarr-core/internal/jobs"
	"github.com/rarebit-one/heyarr-core/internal/testutil"
	"github.com/rarebit-one/heyarr-core/internal/testutil/apiharness"
)

// ---------------------------------------------------------------------------
// --json golden shapes, one per command
// ---------------------------------------------------------------------------
//
// The --json output is a contract with whatever scripts it. Every command has a
// golden file so that a field renamed, dropped or re-nested is a failing test
// rather than a broken pipeline somebody finds a week later. Identifiers the
// test does not control and timestamps are normalised (apiharness.Normalise);
// everything else is asserted byte for byte.

func TestLibraryAddJSONShape(t *testing.T) {
	h := newAPIHarness(t)
	out := h.mustRun("library", "add", "films", "--content-type", "movie",
		"--root", "/srv/films", "--json")
	testutil.Golden(t, "testdata/library_add.json", []byte(apiharness.Normalise(out)))
}

func TestLibraryListJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("library", "list", "--json")
	testutil.Golden(t, "testdata/library_list.json", []byte(apiharness.Normalise(out)))
}

func TestWorksListJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("works", "list", "--json")
	testutil.Golden(t, "testdata/works_list.json", []byte(apiharness.Normalise(out)))
}

func TestWorksShowJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("works", "show", apiharness.Work1ID, "--json")
	testutil.Golden(t, "testdata/works_show.json", []byte(apiharness.Normalise(out)))
}

func TestAssetsListJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("assets", "list", "--json")
	testutil.Golden(t, "testdata/assets_list.json", []byte(apiharness.Normalise(out)))
}

func TestJobsListJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("jobs", "list", "--json")
	testutil.Golden(t, "testdata/jobs_list.json", []byte(apiharness.Normalise(out)))
}

func TestJobsShowJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("jobs", "show", apiharness.JobDeadID, "--json")
	testutil.Golden(t, "testdata/jobs_show.json", []byte(apiharness.Normalise(out)))
}

func TestJobsRetryJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("jobs", "retry", apiharness.JobDeadID, "--json")
	testutil.Golden(t, "testdata/jobs_retry.json", []byte(apiharness.Normalise(out)))
}

func TestBlobsStatJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("blobs", "stat", apiharness.Blob1Hash, "--json")
	testutil.Golden(t, "testdata/blobs_stat.json", []byte(apiharness.Normalise(out)))
}

// blobContent is fixed, so its BLAKE3 digest is fixed too and the golden files
// can carry the real hash rather than a placeholder. A hash normalised away is
// a hash nothing is asserting.
const blobContent = "the very same bytes"

func TestBlobsCatJSONShape(t *testing.T) {
	h := newAPIHarness(t)
	desc := h.PutBlob(blobContent)
	target := filepath.Join(h.DataDir, "out.bin")

	out := h.mustRun("blobs", "cat", desc.Hash.String(), "--output", target, "--json")
	testutil.Golden(t, "testdata/blobs_cat.json", []byte(h.NormalisePaths(apiharness.Normalise(out))))

	got, err := os.ReadFile(target) // #nosec G304 -- a path this test just wrote
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != blobContent {
		t.Errorf("the file holds %q, want %q", got, blobContent)
	}
}

func TestBlobsVerifyJSONShape(t *testing.T) {
	h := newAPIHarness(t)
	desc := h.PutBlob(blobContent)
	out := h.mustRun("blobs", "verify", desc.Hash.String(), "--json")
	testutil.Golden(t, "testdata/blobs_verify.json", []byte(apiharness.Normalise(out)))
}

func TestScanQueuedJSONShape(t *testing.T) {
	h := newAPIHarness(t).seed()
	out := h.mustRun("scan", "films", "--json")
	testutil.Golden(t, "testdata/scan_queued.json", []byte(apiharness.Normalise(out)))
}

// ---------------------------------------------------------------------------
// Behaviour
// ---------------------------------------------------------------------------

// A problem document is the server explaining itself. Rendering it as a status
// code throws away the half a human needed.
func TestAProblemDocumentIsRenderedAsItsDetail(t *testing.T) {
	h := newAPIHarness(t).seed()

	tests := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "an unknown work",
			args: []string{"works", "show", "01990000-0000-7000-8000-00000000zzzz"},
			want: "no work with that identifier",
		},
		{
			name: "an unknown blob",
			args: []string{"blobs", "stat", apiharness.Blob2Hash[:len(apiharness.Blob2Hash)-1] + "3"},
			want: "no blob is recorded with the hash",
		},
		{
			name: "an unusable filter value",
			args: []string{"jobs", "list", "--state", "confused"},
			want: "state must be one of",
		},
		{
			name: "a library with no roots to scan",
			args: []string{"scan", "books"},
			want: "has no enabled roots",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := h.run(tt.args...)
			if err == nil {
				t.Fatalf("heyarr %s succeeded", strings.Join(tt.args, " "))
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to contain %q", err, tt.want)
			}
			// The status code alone is what a lazy client prints instead.
			if strings.Contains(err.Error(), "404") || strings.Contains(err.Error(), "status") {
				t.Errorf("the error reads like a status code rather than an explanation: %q", err)
			}
		})
	}
}

// A malformed hash and an absent one are different mistakes, and the CLI must
// say which. Collapsing them makes a script retry a request that can never
// succeed.
func TestAMalformedHashAndAnAbsentOneAreDifferentAnswers(t *testing.T) {
	h := newAPIHarness(t).seed()

	_, _, err := h.run("blobs", "stat", "not-a-hash")
	if err == nil {
		t.Fatal("a malformed hash was accepted")
	}
	if !strings.Contains(err.Error(), "blake3:") {
		t.Errorf("the error does not say what a hash looks like: %q", err)
	}

	absent := "blake3:" + strings.Repeat("9", 64)
	_, _, err = h.run("blobs", "stat", absent)
	if err == nil {
		t.Fatal("an absent blob was reported as present")
	}
	if !strings.Contains(err.Error(), "no blob is recorded") {
		t.Errorf("an absent blob was not reported as absent: %q", err)
	}
}

// A listing must follow the cursors. One page and a silent stop is the failure
// this whole client exists to not have: it returns rows and no indication that
// there are more.
func TestAListingFollowsPaginationCursorsToTheEnd(t *testing.T) {
	h := newAPIHarness(t).seed()

	// Three works, two per page, so the walk must make at least two requests.
	out := h.mustRun("works", "list", "--json", "--page-size", "2")
	var works []client.Work
	if err := json.Unmarshal([]byte(out), &works); err != nil {
		t.Fatalf("works list --json is not JSON: %v\n%s", err, out)
	}
	if len(works) != 3 {
		t.Fatalf("the listing returned %d works, want 3 — it stopped at a page boundary\n%s",
			len(works), out)
	}
	seen := map[string]bool{}
	for _, w := range works {
		if seen[w.ID] {
			t.Errorf("the work %s was returned twice", w.ID)
		}
		seen[w.ID] = true
	}
	for _, want := range []string{apiharness.Work1ID, apiharness.Work2ID, apiharness.Work3ID} {
		if !seen[want] {
			t.Errorf("the work %s was skipped", want)
		}
	}

	// And --limit stops early rather than being ignored.
	out = h.mustRun("works", "list", "--json", "--page-size", "2", "--limit", "1")
	works = nil
	if err := json.Unmarshal([]byte(out), &works); err != nil {
		t.Fatal(err)
	}
	if len(works) != 1 {
		t.Errorf("--limit 1 returned %d works", len(works))
	}
}

// An empty listing is [], never null: the difference shows up as a nil
// dereference in somebody's script rather than here.
func TestAnEmptyListingIsAnEmptyArray(t *testing.T) {
	h := newAPIHarness(t)
	for _, args := range [][]string{
		{"library", "list", "--json"},
		{"works", "list", "--json"},
		{"assets", "list", "--json"},
		{"jobs", "list", "--json"},
		{"peers", "list", "--json"},
	} {
		out := h.mustRun(args...)
		if strings.TrimSpace(out) != "[]" {
			t.Errorf("heyarr %s printed %q, want []", strings.Join(args, " "), strings.TrimSpace(out))
		}
	}
}

// ---------------------------------------------------------------------------
// --wait
// ---------------------------------------------------------------------------

// The acceptance criterion, and the reason the flag exists: a CLI that exits 0
// when the work failed is worse than no CLI.
func TestScanWaitExitsNonZeroWhenTheJobDies(t *testing.T) {
	h := newAPIHarness(t).seed()

	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		out, _, err := h.run("scan", "films", "--wait", "--json",
			"--poll-interval", "50ms", "--wait-timeout", "60s")
		done <- result{out, err}
	}()

	// Wait for the job to exist rather than sleeping and hoping: the scan is
	// enqueued by another goroutine, and a fixed wait here is a bet on machine
	// speed that CI eventually loses.
	h.KillJob(h.AwaitScanJob())

	select {
	case got := <-done:
		if got.err == nil {
			t.Fatalf("scan --wait exited 0 with a dead scan job\n%s", got.stdout)
		}
		if !errors.Is(got.err, ErrScanFailed) {
			t.Errorf("error = %v, want it to wrap ErrScanFailed", got.err)
		}
		if !strings.Contains(got.err.Error(), "dead") {
			t.Errorf("the error does not say the job is dead: %v", got.err)
		}
		testutil.Golden(t, "testdata/scan_wait_dead.json", []byte(apiharness.Normalise(got.stdout)))
	case <-time.After(60 * time.Second):
		t.Fatal("scan --wait never returned after its job died")
	}
}

// The other half of the contract: it exits 0 when the work actually succeeded.
func TestScanWaitExitsZeroWhenTheJobSucceeds(t *testing.T) {
	h := newAPIHarness(t).seed()

	type result struct {
		stdout string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		out, _, err := h.run("scan", "films", "--wait", "--json",
			"--poll-interval", "50ms", "--wait-timeout", "60s")
		done <- result{out, err}
	}()

	id := h.AwaitScanJob()
	ctx := context.Background()
	claimed, err := h.Jobs.Claim(ctx, jobs.ClaimOptions{
		Owner: "test-worker", Types: []string{"scan_library"}, LeaseTTL: time.Minute,
	})
	if err != nil {
		t.Fatalf("claiming the scan job: %v", err)
	}
	if claimed.ID != id {
		t.Fatalf("claimed %s, want %s", claimed.ID, id)
	}
	if err := h.Jobs.Complete(ctx, claimed.ID, "test-worker"); err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("scan --wait exited non-zero for a scan that succeeded: %v\n%s", got.err, got.stdout)
		}
		testutil.Golden(t, "testdata/scan_wait_succeeded.json", []byte(apiharness.Normalise(got.stdout)))
	case <-time.After(60 * time.Second):
		t.Fatal("scan --wait never returned after its job succeeded")
	}
}

// ---------------------------------------------------------------------------
// Blob bytes
// ---------------------------------------------------------------------------

// The resume idiom: Range: bytes=<offset>- plus If-Range with the blob's own
// validator. A 206 continues the file; a 200 means the range was not honoured
// and the partial file must be discarded rather than appended to.
func TestBlobsCatResumesFromAPartialFile(t *testing.T) {
	h := newAPIHarness(t)
	desc := h.PutBlob(blobContent)
	target := filepath.Join(h.DataDir, "partial.bin")

	// Half a download, as an interrupted transfer would have left it.
	head := blobContent[:8]
	if err := os.WriteFile(target, []byte(head), 0o600); err != nil {
		t.Fatal(err)
	}

	out := h.mustRun("blobs", "cat", desc.Hash.String(), "--output", target, "--resume", "--json")
	var summary catOutput
	if err := json.Unmarshal([]byte(out), &summary); err != nil {
		t.Fatalf("blobs cat --json is not JSON: %v\n%s", err, out)
	}
	if !summary.Resumed {
		t.Errorf("the transfer did not resume: %+v", summary)
	}
	if summary.StartedFrom != int64(len(head)) {
		t.Errorf("started from %d, want %d", summary.StartedFrom, len(head))
	}
	if summary.BytesWritten != int64(len(blobContent)-len(head)) {
		t.Errorf("wrote %d bytes, want the %d that were missing",
			summary.BytesWritten, len(blobContent)-len(head))
	}

	// The whole point: the file on disk is the blob, byte for byte.
	got, err := os.ReadFile(target) // #nosec G304 -- a path this test just wrote
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != blobContent {
		t.Fatalf("the resumed file is %q, want %q", got, blobContent)
	}

	// And a resume against a file that is already complete asks for a range
	// past the end, which the server refuses rather than silently duplicating
	// bytes.
	if _, _, err := h.run("blobs", "cat", desc.Hash.String(),
		"--output", target, "--resume", "--json"); err == nil {
		t.Error("resuming a complete file was reported as more work done")
	}
	after, err := os.ReadFile(target) // #nosec G304 -- a path this test just wrote
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != blobContent {
		t.Errorf("a refused resume changed the file: %q", after)
	}
}

// Mixing a JSON summary and the bytes on stdout would produce neither.
func TestBlobsCatRefusesToMixJSONAndBytesOnStdout(t *testing.T) {
	h := newAPIHarness(t)
	desc := h.PutBlob(blobContent)
	if _, _, err := h.run("blobs", "cat", desc.Hash.String(), "--json"); err == nil {
		t.Error("--json without --output was accepted")
	}
}

// Verification happens on the bytes as received (invariant 1). Corrupt the
// stored bytes behind the CAS's back and the CLI must notice, because it
// hashes what arrived rather than asking the server whether it is happy.
func TestBlobsVerifyFailsOnBytesThatDoNotHashToTheirName(t *testing.T) {
	h := newAPIHarness(t)
	desc := h.PutBlob(blobContent)
	h.mustRun("blobs", "verify", desc.Hash.String(), "--json")

	apiharness.CorruptBlobFile(t, h.Harness, desc.Hash.String())

	out, _, err := h.run("blobs", "verify", desc.Hash.String(), "--json")
	if err == nil {
		t.Fatalf("verify passed on corrupt bytes\n%s", out)
	}
	if !strings.Contains(err.Error(), "did not verify") {
		t.Errorf("error = %q, want it to say the bytes did not verify", err)
	}
}

// `desired blocked` and `desired unblock` are script-facing (#813), so their
// --json shapes are goldens. The candidate carries slashes, as a feed's
// enclosure URL does, which only survive the trip as an escaped path segment.
func TestDesiredBlockedAndUnblockJSONShapes(t *testing.T) {
	h := newAPIHarness(t).seed()
	const want, candidate = "01990000-0000-7000-8000-0000000000d1", "https://feeds.example/ep/1.mp3"
	h.Exec(`INSERT INTO quality_profiles
		(id, name, description, accept, prefer, terminal, seeded, created_at, updated_at)
		VALUES ('01990000-0000-7000-8000-0000000000q1', 'any', '', '[]', '[]', '[]', 0, ?, ?)`,
		apiharness.SeedTime, apiharness.SeedTime)
	h.Exec(`INSERT INTO desired_items
		(id, scope, work_id, edition_id, quality_profile_id, monitor, reason, created_at, updated_at)
		VALUES (?, 'work', ?, NULL, '01990000-0000-7000-8000-0000000000q1', 1, '', ?, ?)`,
		want, apiharness.Work1ID, apiharness.SeedTime, apiharness.SeedTime)
	h.Exec(`INSERT INTO blocked_releases
		(id, desired_item_id, provider, candidate_id, title, detail, reason, blocked_at)
		VALUES ('01990000-0000-7000-8000-0000000000b1', ?, 'fake-indexer', ?, 'Episode 1',
		        'no library for the content type', 'ingest_failed', ?)`,
		want, candidate, apiharness.SeedTime)

	out := h.mustRun("desired", "blocked", want, "--json")
	testutil.Golden(t, "testdata/desired_blocked.json", []byte(apiharness.Normalise(out)))

	out = h.mustRun("desired", "unblock", want, candidate, "--provider", "fake-indexer", "--json")
	testutil.Golden(t, "testdata/desired_unblock.json", []byte(apiharness.Normalise(out)))

	if out := h.mustRun("desired", "blocked", want); !strings.Contains(out, "nothing is blocked") {
		t.Errorf("after unblocking the only block, blocked said %q", out)
	}
	if _, _, err := h.run("desired", "unblock", want, candidate); err == nil {
		t.Error("unblocking a release that is not blocked succeeded")
	}

	// `desired block` (#819) puts a block back by hand. The last search
	// offered nothing here, so the provider is named.
	out = h.mustRun("desired", "block", want, candidate, "--provider", "fake-indexer",
		"--detail", "a program, not an episode", "--json")
	testutil.Golden(t, "testdata/desired_block.json", []byte(apiharness.Normalise(out)))
	if _, _, err := h.run("desired", "block", want, "infohash:unoffered"); err == nil {
		t.Error("blocking an unoffered candidate with no provider succeeded")
	}
}

// TestContentTypeHelpNamesTheValidatorsVocabulary (#814): every --content-type
// flag that lists the vocabulary lists exactly what the server accepts. The
// library flag said "movie, show, book, music" while the server refused "show"
// and accepted series, document and game.
func TestContentTypeHelpNamesTheValidatorsVocabulary(t *testing.T) {
	root := newHeyarrTree(cli.Options{})
	want := strings.Join(identification.ContentTypes(), ", ")
	for _, path := range [][]string{{"library", "add"}, {"desired", "add"}} {
		cmd, _, err := root.Find(path)
		if err != nil {
			t.Fatalf("%v: %v", path, err)
		}
		f := cmd.Flags().Lookup("content-type")
		if f == nil {
			t.Fatalf("%v has no --content-type", path)
		}
		if !strings.Contains(f.Usage, want) {
			t.Errorf("%v --content-type usage %q does not list %q", path, f.Usage, want)
		}
		if strings.Contains(f.Usage, "show") {
			t.Errorf("%v --content-type usage still names \"show\": %q", path, f.Usage)
		}
	}
}
