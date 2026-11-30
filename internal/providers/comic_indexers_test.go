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
