package indexers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/rarebit-one/heyarr-core/internal/providers"
)

func TestProwlarrRestrictedIndexers(t *testing.T) {
	const good = `[{"id":1,"enable":true,"definitionName":"general"},{"id":7,"enable":true,"definitionName":"comics"}]`
	cases := []struct {
		name, list, releases string
		comic                bool
		ids                  []string
		wantErr              bool
		search               bool
	}{
		{"ordinary excludes restricted", good, `[{"title":"one","indexerId":1}]`, false, []string{"1"}, false, true},
		{"explicit issue includes restricted", good, `[{"title":"one","indexerId":7}]`, true, []string{"1", "7"}, false, true},
		{"legacy numbered book excluded", good, `[]`, false, []string{"1"}, false, true},
		{"disabled", `[{"id":1,"enable":true},{"id":7,"enable":false,"definitionName":"comics"}]`, `[]`, true, nil, true, false},
		{"missing", `[{"id":1,"enable":true}]`, `[]`, false, nil, true, false},
		{"reused", `[{"id":1,"enable":true},{"id":7,"enable":true,"definitionName":"other"}]`, `[]`, false, nil, true, false},
		{"duplicate", `[{"id":7,"enable":true,"definitionName":"comics"},{"id":7,"enable":true,"definitionName":"comics"}]`, `[]`, true, nil, true, false},
		{"unknown enable", `[{"id":1},{"id":7,"enable":true,"definitionName":"comics"}]`, `[]`, false, nil, true, false},
		{"no eligible", `[{"id":7,"enable":true,"definitionName":"comics"}]`, `[]`, false, nil, true, false},
		{"invalid list", `null`, `[]`, true, nil, true, false},
		{"unexpected result", good, `[{"title":"wrong","indexerId":7}]`, false, []string{"1"}, true, true},
		{"missing result id", good, `[{"title":"wrong"}]`, true, []string{"1", "7"}, true, true},
		{"null results", good, `null`, true, []string{"1", "7"}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var search bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/indexer":
					_, _ = fmt.Fprint(w, tc.list)
				case "/api/v1/search":
					search = true
					if got := r.URL.Query()["indexerIds"]; !reflect.DeepEqual(got, tc.ids) {
						t.Errorf("indexerIds = %v, want %v", got, tc.ids)
					}
					_, _ = fmt.Fprint(w, tc.releases)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			c, err := NewProwlarr(ProwlarrOptions{Name: "test", Endpoint: srv.URL, APIKey: "secret", ComicOnlyIndexers: []providers.ComicOnlyIndexer{{ID: 7, Definition: "comics"}}})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Search(t.Context(), providers.Query{Title: "Alien #1", ContentType: "book", ComicIssue: tc.comic})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatal("credential leaked")
			}
			if search != tc.search {
				t.Fatalf("search made = %v, want %v", search, tc.search)
			}
		})
	}
}

func TestProwlarrRestrictedLookupFailureNeverSearches(t *testing.T) {
	searched := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/search" {
			searched = true
		}
		http.Error(w, "private detail", http.StatusBadGateway)
	}))
	defer srv.Close()
	c, err := NewProwlarr(ProwlarrOptions{Name: "test", Endpoint: srv.URL, ComicOnlyIndexers: []providers.ComicOnlyIndexer{{ID: 7, Definition: "comics"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Search(t.Context(), providers.Query{Title: "Alien #1", ComicIssue: true})
	if err == nil || searched || strings.Contains(err.Error(), "private detail") {
		t.Fatalf("error=%v searched=%v", err, searched)
	}
}

func TestProwlarrRestrictedKeepsSourceAndProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/indexer" {
			_, _ = fmt.Fprint(w, `[{"id":7,"enable":true,"definitionName":"comics","privacy":"private"}]`)
			return
		}
		_, _ = fmt.Fprint(w, `[{"title":"Alien 001 (2021)","indexerId":7,"guid":"release-1","downloadUrl":"https://example.invalid/get?token=secret","protocol":"torrent"}]`)
	}))
	defer srv.Close()
	c, err := NewProwlarr(ProwlarrOptions{Name: "aggregator", Endpoint: srv.URL, ComicOnlyIndexers: []providers.ComicOnlyIndexer{{ID: 7, Definition: "comics"}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Search(t.Context(), providers.Query{Title: "Alien #1", ComicIssue: true})
	if err != nil || len(got) != 1 {
		t.Fatalf("results=%v error=%v", got, err)
	}
	if got[0].Provider != "aggregator" || got[0].Source.Reveal() != "https://example.invalid/get?token=secret" || got[0].Protocol != "torrent" {
		t.Fatalf("candidate lost source/provider/protocol: %+v", got[0])
	}
}

func TestProwlarrRestrictedHealthChecksEligibility(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		healthy    bool
	}{
		{"valid", `[{"id":1,"enable":true,"definitionName":"general"},{"id":7,"enable":true,"definitionName":"comics"}]`, true},
		{"disabled", `[{"id":1,"enable":true},{"id":7,"enable":false,"definitionName":"comics"}]`, false},
		{"missing", `[{"id":1,"enable":true}]`, false},
		{"changed", `[{"id":1,"enable":true},{"id":7,"enable":true,"definitionName":"other"}]`, false},
		{"no ordinary eligible", `[{"id":7,"enable":true,"definitionName":"comics"}]`, false},
		{"invalid list", `null`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, tc.list) }))
			defer srv.Close()
			c, err := NewProwlarr(ProwlarrOptions{Name: "test", Endpoint: srv.URL, ComicOnlyIndexers: []providers.ComicOnlyIndexer{{ID: 7, Definition: "comics"}}})
			if err != nil {
				t.Fatal(err)
			}
			h := c.Check(t.Context())
			if h.Healthy != tc.healthy {
				t.Fatalf("health=%+v", h)
			}
		})
	}
}
