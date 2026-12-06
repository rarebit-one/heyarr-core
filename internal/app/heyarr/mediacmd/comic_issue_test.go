package mediacmd

import (
	"strings"
	"testing"
)

func TestComicIssueCLIUsesExplicitIdentity(t *testing.T) {
	h := newAPIHarness(t)
	seedOwned(h)
	h.mustRun("desired", "add", "Alien #1", "--content-type", "book", "--comic-series", "Alien", "--comic-issue", "1", "--year", "2021", "--quality-profile", "owned")
	var key, attrs string
	if err := h.DB.Reader().QueryRow(`SELECT work_key,attributes FROM works WHERE title='Alien #1'`).Scan(&key, &attrs); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "comic-issue:") || !strings.Contains(attrs, `"year":2021`) {
		t.Fatalf("wrong identity: %s %s", key, attrs)
	}
	for _, args := range [][]string{
		{"desired", "add", "Alien #2", "--content-type", "book", "--comic-series", "Alien", "--year", "2021"},
		{"desired", "add", "Alien #2", "--content-type", "book", "--comic-issue", "2", "--year", "2021"},
		{"desired", "add", "Alien #2", "--content-type", "book", "--comic-series", "Alien", "--comic-issue", "2"},
		{"desired", "add", "Alien #2", "--content-type", "movie", "--comic-series", "Alien", "--comic-issue", "2", "--year", "2021"},
	} {
		if _, _, err := h.run(args...); err == nil {
			t.Fatalf("accepted incomplete identity: %v", args)
		}
	}
}
