//nolint:bodyclose // responses closed by the test harness
package resources_test

import (
	"net/http"
	"strings"
	"testing"
)

func TestComicIssueWantRequiresConsistentExplicitIdentity(t *testing.T) {
	h := newHarness(t).seed()
	bad := postDesired(t, h, `{"work":{"content_type":"book","title":"Batman #1","year":2021,"comic_issue":{"series":"Alien","number":1,"year":2021}},"quality_profile":"living-room"}`)
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("unrelated title accepted: %d %s", bad.StatusCode, h.body(bad))
	}
	bad = postDesired(t, h, `{"work":{"content_type":"book","title":"Alien #1","year":2022,"comic_issue":{"series":"Alien","number":1,"year":2021}},"quality_profile":"living-room"}`)
	if bad.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong year accepted: %d %s", bad.StatusCode, h.body(bad))
	}
	good := postDesired(t, h, `{"work":{"content_type":"book","title":"Alien #1","year":2021,"comic_issue":{"series":"Alien","number":1,"year":2021}},"quality_profile":"living-room"}`)
	if good.StatusCode != http.StatusCreated {
		t.Fatalf("status %d %s", good.StatusCode, h.body(good))
	}
	want := decodeDesired(t, h, good)
	workID, _ := want["work_id"].(string)
	if workID == "" {
		t.Fatal("no work id")
	}
	got := h.get("/api/v1/works/" + workID)
	body := string(h.body(got))
	if !strings.Contains(body, `"work_key":"comic-issue:`) || !strings.Contains(body, `"comic_issue":`) {
		t.Fatalf("explicit identity absent: %s", body)
	}
	if r := h.patchWork(t, workID, `{"title":"Batman #1"}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("identity-changing title accepted: %d", r.StatusCode)
	}
	if r := h.patchWork(t, workID, `{"year":2022}`); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("identity-changing year accepted: %d", r.StatusCode)
	}
}

func TestComicPublicationRequiresBlobEvidence(t *testing.T) {
	h := newHarness(t).seed()
	before := h.publications(t, "?format=epub")
	if len(before) != 1 {
		t.Fatalf("expected seeded EPUB, got %d", len(before))
	}
	a := before[0]
	h.exec(`UPDATE works SET work_key='comic-issue:test', attributes='{}' WHERE id=(SELECT e.work_id FROM assets a JOIN editions e ON e.id=a.edition_id WHERE a.id=?)`, a.AssetID)
	if len(h.publications(t, "?format=epub")) != 0 {
		t.Fatal("publication without evidence was exposed")
	}
	if r := h.get("/api/v1/publications/" + a.AssetID); r.StatusCode == http.StatusOK {
		t.Fatal("individual publication without evidence was exposed")
	}
	h.exec(`UPDATE works SET attributes=json_object('comic_matched_blob',?) WHERE id=(SELECT e.work_id FROM assets a JOIN editions e ON e.id=a.edition_id WHERE a.id=?)`, a.BlobHash, a.AssetID)
	items := h.publications(t, "?format=epub")
	if len(items) != 1 || items[0].AssetID != a.AssetID {
		t.Fatal("matched publication was not exposed")
	}
}
