package identification

import "testing"

func TestSeriesReleaseTitleMatches(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, release, title string
		year                 int
		want                 bool
	}{
		{"exact", "The.Clockmaker.S01E01.1080p.WEB-DL", "The Clockmaker", 2010, true},
		{"other series sharing title", "The.Clockmaker.and.Daughter.S01E01.720p", "The Clockmaker", 2010, false},
		{"different series special", "Clockmaker.Untold.Stories.S00E01", "Clockmaker", 2010, false},
		{"website prefix", "www.index.example - Clockmaker S02E01 1080p", "Clockmaker", 2010, true},
		{"dotted title before dash", "The.Clockmaker - S01E01 1080p", "The Clockmaker", 2010, true},
		{"matching year", "Clockmaker.2010.S02E01.1080p", "Clockmaker", 2010, true},
		{"different remake", "Clockmaker.2024.S02E01.1080p", "Clockmaker", 2010, false},
		{"season pack", "Clockmaker Season 2 Complete 1080p", "Clockmaker", 2010, true},
		{"number within title", "Station 19 S01E01 1080p", "Station 19", 2018, true},
		{"no marker", "Clockmaker 1080p", "Clockmaker", 2010, false},
		{"no title", "S01E01 1080p", "Clockmaker", 2010, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SeriesReleaseTitleMatches(tc.release, tc.title, tc.year); got != tc.want {
				t.Errorf("SeriesReleaseTitleMatches(%q, %q, %d) = %v, want %v", tc.release, tc.title, tc.year, got, tc.want)
			}
		})
	}
}
