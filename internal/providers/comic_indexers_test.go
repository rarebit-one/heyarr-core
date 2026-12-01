package providers

import "testing"

func TestComicOnlyIndexerConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		indexes    []ComicOnlyIndexer
		valid      bool
	}{
		{"valid", "prowlarr", []ComicOnlyIndexer{{ID: 7, Definition: "comics"}}, true},
		{"wrong provider", "torznab", []ComicOnlyIndexer{{ID: 7, Definition: "comics"}}, false},
		{"missing definition", "prowlarr", []ComicOnlyIndexer{{ID: 7}}, false},
		{"invalid id", "prowlarr", []ComicOnlyIndexer{{ID: 0, Definition: "comics"}}, false},
		{"duplicate", "prowlarr", []ComicOnlyIndexer{{ID: 7, Definition: "comics"}, {ID: 7, Definition: "other"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Validate([]Entry{{Name: "indexer", Type: tc.kind, Endpoint: "http://localhost:9696", APIKey: "k", ComicOnlyIndexers: tc.indexes}})
			if (err == nil) != tc.valid {
				t.Fatalf("Validate error = %v", err)
			}
			if tc.valid && (len(got) != 1 || len(got[0].ComicOnlyIndexers) != 1 || got[0].ComicOnlyIndexers[0] != tc.indexes[0]) {
				t.Fatalf("resolved = %+v", got)
			}
		})
	}
}

func TestComicOnlyRejectsDuplicateProwlarrEndpoints(t *testing.T) {
	disabled := false
	for _, tc := range []struct {
		name, first, second               string
		firstRestricted, secondRestricted bool
		disabled                          bool
		wantErr                           bool
	}{
		{"mixed", "http://example.test", "http://example.test/", true, false, false, true},
		{"reverse mixed", "http://example.test", "http://EXAMPLE.TEST.:80/", false, true, false, true},
		{"same restrictions", "https://example.test/prowlarr", "https://EXAMPLE.test:443/prowlarr/", true, true, false, true},
		{"clean path", "http://example.test/a/../prowlarr", "http://example.test:80/prowlarr/", true, false, false, true},
		{"unrestricted unchanged", "http://example.test", "http://example.test/", false, false, false, false},
		{"disabled ignored", "http://example.test", "http://example.test/", true, false, true, false},
		{"distinct port", "http://example.test:9696", "http://example.test:9697", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Entry{Name: "a", Type: "prowlarr", Endpoint: tc.first, APIKey: "k"}
			b := Entry{Name: "b", Type: "prowlarr", Endpoint: tc.second, APIKey: "k"}
			if tc.firstRestricted {
				a.ComicOnlyIndexers = []ComicOnlyIndexer{{ID: 7, Definition: "comic"}}
			}
			if tc.secondRestricted {
				b.ComicOnlyIndexers = []ComicOnlyIndexer{{ID: 7, Definition: "comic"}}
			}
			if tc.disabled {
				b.Enabled = &disabled
			}
			_, err := Validate([]Entry{a, b})
			if (err != nil) != tc.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
