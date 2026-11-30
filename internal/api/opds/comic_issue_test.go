package opds_test

import (
	"net/http"
	"testing"
)

func TestComicIssueOPDSRequiresBlobEvidence(t *testing.T) {
	h := newHarness(t)
	var hash string
	if err := h.db.Reader().QueryRow(`SELECT blob_hash FROM assets WHERE id='aea1'`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	h.exec(`UPDATE works SET work_key='comic-issue:test', attributes='{}' WHERE id='wa'`)
	for _, id := range []string{"ea1", "aea1"} {
		resp := h.get("/opds/download/"+id, true)
		_ = resp.Body.Close()
		if got := resp.StatusCode; got != http.StatusNotFound {
			t.Fatalf("%s without evidence status %d", id, got)
		}
	}
	resp := h.get("/opds/publications", true)
	defer func() { _ = resp.Body.Close() }()
	for _, entry := range parseFeed(t, resp).Entries {
		if entry.Title == "The Long Survey" {
			t.Fatal("unmatched comic visible in feed")
		}
	}
	h.exec(`UPDATE works SET attributes=json_object('comic_matched_blob',?) WHERE id='wa'`, hash)
	for _, id := range []string{"ea1", "aea1"} {
		resp := h.get("/opds/download/"+id, true)
		_ = resp.Body.Close()
		if got := resp.StatusCode; got != http.StatusOK {
			t.Fatalf("%s with evidence status %d", id, got)
		}
	}
}
