package identification

import (
	"regexp"
	"strconv"
	"strings"
)

// A common indexer prepends its site to a release, separated from the name by
// a dash. Strip only the explicit web address, never arbitrary title words.
var releaseSitePrefix = regexp.MustCompile(`(?i)^\s*(?:(?:https?://)(?:www\.)?|www\.)[a-z0-9][a-z0-9-]*(?:\.[a-z0-9-]+)+\s+-\s+`)

// SeriesReleaseTitleMatches compares the complete name before the episode or
// season marker with the requested series. A substring search hit is not proof
// of identity: "Example and Daughter" is not the series "Example". A missing
// or unreadable title fails closed. A trailing release year is allowed only
// when it agrees with the known work year (when one is available).
//
// This checks the release's assertion, not canonical identity. An alternate
// title cannot be inferred here and needs an explicit alias to be supported.
func SeriesReleaseTitleMatches(releaseTitle, workTitle string, workYear int) bool {
	releaseTitle = releaseSitePrefix.ReplaceAllString(releaseTitle, "")
	var prefix string
	switch {
	case reSxxExx.FindStringIndex(releaseTitle) != nil:
		prefix = releaseTitle[:reSxxExx.FindStringIndex(releaseTitle)[0]]
	case reNxNN.FindStringIndex(releaseTitle) != nil:
		prefix = releaseTitle[:reNxNN.FindStringIndex(releaseTitle)[0]]
	default:
		match := reTitleSeason.FindStringSubmatch(releaseTitle)
		if match == nil {
			return false
		}
		prefix = match[1]
	}
	wanted := normalizeName(workTitle)
	if wanted == "" {
		return false
	}
	if normalizeName(prefix) == wanted {
		return true
	}
	tokens := tokenize(prefix)
	if len(tokens) < 2 {
		return false
	}
	last := tokens[len(tokens)-1]
	_, isYear := parseYear(last)
	if !isYear || normalizeName(strings.Join(tokens[:len(tokens)-1], " ")) != wanted {
		return false
	}
	year, _ := strconv.Atoi(last)
	return workYear == 0 || year == workYear
}
