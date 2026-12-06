package mediaworker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/domain/identification"
)

func TestComicSearchRejectsWrongIssueBeforeQualityScoring(t *testing.T) {
	h := newSearchHarness(t)
	setComicWork(t, h)
	wrong, right := offer("wrong", 2160, "hevc"), offer("right", 1080, "h264")
	wrong.Title, right.Title = "Blade Runner 2019 003 (2019).cbr", "Blade Runner 2019 005 (2019).cbr"
	h.fake.Offer("Blade Runner 2019 #5", wrong, right)
	if err := h.run(t); err != nil {
		t.Fatal(err)
	}
	selected, err := h.cat.SelectedCandidate(t.Context(), h.want)
	if err != nil {
		t.Fatal(err)
	}
	if selected.CandidateID != "right" {
		t.Fatalf("selected %s instead of requested issue", selected.CandidateID)
	}
}

func TestComicIngestRejectsWrongPreviouslySelectedFile(t *testing.T) {
	h := newIngestHarness(t)
	h.selectAndComplete(t, "Blade Runner 2019 003 (2019).cbr", []byte("not the wanted issue"))
	// This represents a selection persisted before the search gate existed.
	setComicWork(t, h.searchHarness)
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	if h.state(t).Managed || h.count(t, `SELECT count(*) FROM assets`) != 0 {
		t.Fatal("wrong issue was ingested")
	}
	if h.count(t, `SELECT count(*) FROM blocked_releases WHERE desired_item_id=? AND reason='verification_failed'`, h.want) != 1 {
		t.Fatal("wrong release was not blocked")
	}
}

func TestComicIngestAcceptsMatchingPreviouslySelectedFile(t *testing.T) {
	h := newIngestHarness(t)
	h.selectAndComplete(t, "Blade Runner 2019 005 (2019).cbr", []byte("matching issue bytes"))
	setComicWork(t, h.searchHarness)
	h.exec(t, `UPDATE libraries SET content_type='book' WHERE id='lib1'`)
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	if !h.state(t).Managed || h.count(t, `SELECT count(*) FROM assets`) != 1 {
		t.Fatal("matching issue was not ingested")
	}
}

func TestComicIngestRejectsBundleWithoutWantedFile(t *testing.T) {
	h := newIngestHarness(t)
	path := h.selectAndComplete(t, "Blade Runner 2019 003 (2019).cbr", []byte("wrong issue"))
	dir := filepath.Join(h.downloads, "bundle")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, filepath.Join(dir, filepath.Base(path))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Blade Runner 2019 004 (2019).cbr"), []byte("also wrong"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE acquisitions SET local_path=?,remote_path=? WHERE desired_item_id=?`, dir, dir, h.want)
	setComicWork(t, h.searchHarness)
	if err := h.ingest(t); err != nil {
		t.Fatal(err)
	}
	if h.state(t).Managed || h.count(t, `SELECT count(*) FROM assets`) != 0 {
		t.Fatal("wrong bundle was ingested")
	}
}

func TestComicPayloadRequiresOneMatchingFile(t *testing.T) {
	target := identification.ComicIssueTarget{Series: "Blade Runner 2019", Number: 5, Year: 2019}
	for _, tc := range []struct {
		name  string
		files []string
		want  string
		fail  bool
	}{
		{"wrong file despite previously selected release", []string{"Blade Runner 2019 003 (2019).cbr"}, "", true},
		{"single matching file", []string{"Blade Runner 2019 005 (2019).cbr"}, "Blade Runner 2019 005 (2019).cbr", false},
		{"matching file with cover count", []string{"Blade Runner 2019 005 (2019) (3 covers) (digital) (Son of Ultron-Empire).cbr"}, "Blade Runner 2019 005 (2019) (3 covers) (digital) (Son of Ultron-Empire).cbr", false},
		{"wrong issue with cover count", []string{"Blade Runner 2019 003 (2019) (3 covers) (digital) (Son of Ultron-Empire).cbr"}, "", true},
		{"bundle selects only target", []string{"Blade Runner 2019 003 (2019).cbr", "Blade Runner 2019 005 (2019).cbr"}, "Blade Runner 2019 005 (2019).cbr", false},
		{"ambiguous bundle", []string{"Blade Runner 2019 005 (2019).cbr", "Blade Runner 2019 005 (2019).cbz"}, "", true},
		{"noncomic file", []string{"Blade Runner 2019 005 (2019).pdf"}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch := verifiedTransfer{pack: len(tc.files) > 1}
			for _, f := range tc.files {
				batch.artifacts = append(batch.artifacts, artifact{Path: f, RelPath: f})
			}
			got, err := selectComicIssueArtifact(batch, target)
			if (err != nil) != tc.fail {
				t.Fatalf("error=%v", err)
			}
			if !tc.fail && (got.pack || len(got.artifacts) != 1 || got.artifacts[0].Path != tc.want) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func setComicWork(t *testing.T, h *searchHarness) {
	t.Helper()
	target := identification.ComicIssueTarget{Series: "Blade Runner 2019", Number: 5, Year: 2019}
	key, err := identification.ComicIssueKey(target)
	if err != nil {
		t.Fatal(err)
	}
	h.exec(t, `UPDATE works SET content_type='book', work_key=?, title='Blade Runner 2019 #5', year=2019, attributes='{"comic_issue":{"series":"Blade Runner 2019","number":5,"year":2019}}' WHERE id='w1'`, key)
}

func TestComicRestrictedRoutingRequiresValidatedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		setup   func(*testing.T, *searchHarness)
		want    bool
		wantErr bool
	}{
		{"typed issue", setComicWork, true, false},
		{"legacy issue title", func(t *testing.T, h *searchHarness) {
			h.exec(t, `UPDATE works SET content_type='book', work_key='book:alien 1:2021', title='Alien #1', year=2021 WHERE id='w1'`)
		}, false, false},
		{"inconsistent typed identity", func(t *testing.T, h *searchHarness) {
			setComicWork(t, h)
			h.exec(t, `UPDATE works SET attributes='{}' WHERE id='w1'`)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSearchHarness(t)
			tc.setup(t, h)
			err := h.run(t)
			if (err != nil) != tc.wantErr {
				t.Fatalf("search error = %v", err)
			}
			if got := h.fake.LastQuery().ComicIssue; got != tc.want {
				t.Fatalf("comic routing = %v, want %v", got, tc.want)
			}
		})
	}
}
