package identification

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ComicIssueTarget identifies only explicitly marked comic issues. Other books,
// including numbered titles and series, are not interpreted as comic issues.
type ComicIssueTarget struct {
	Series string `json:"series"`
	Number int    `json:"number"`
	// Year is the requested issue's publication year, not a volume start year.
	// Matching names must independently state it after the issue number.
	Year int `json:"year"`
}

var (
	comicWords            = regexp.MustCompile(`[[:alnum:]]+`)
	comicAmbiguousSuffix  = regexp.MustCompile(`(?i)^[[:space:]_.\-/]*(?:#|issue[[:space:]_.\-/]*)?[0-9]{1,3}(?:[^0-9]|$)`)
	comicFourDigitRange   = regexp.MustCompile(`^[[:space:]]*[-/][[:space:]]*[0-9]{4}(?:[^0-9]|$)`)
	comicExtraNumber      = regexp.MustCompile(`(?:^|[^[:alnum:]])[0-9]{1,3}(?:[^[:alnum:]]|$)`)
	comicExtraLongNumber  = regexp.MustCompile(`(?:^|[^[:alnum:]])[0-9]{5,}(?:[^[:alnum:]]|$)`)
	comicExtraIssueSuffix = regexp.MustCompile(`(?:^|[^[:alnum:]])[0-9]+[[:alpha:]][[:alnum:]]*(?:[^[:alnum:]]|$)`)
	comicExtraVolume      = regexp.MustCompile(`(?i)(?:^|[^[:alnum:]])(?:v|vol|volume)[[:space:]_.-]*[0-9]+`)
	comicCoverCount       = regexp.MustCompile(`(?i)(?:^|[[:space:].])\([1-9][0-9]{0,2} covers\)`)
	comicExtraMarkedIssue = regexp.MustCompile(`(?i)(?:#|\bissue[[:space:]_.\-/]*)[0-9]+`)
	comicYear             = regexp.MustCompile(`[0-9]{4}`)
)

// ParseComicIssueTarget accepts explicit work metadata only; legacy titles and
// keys cannot safely distinguish issue requests from ordinary numbered books.
func ParseComicIssueTarget(attrs string) (target ComicIssueTarget, marked bool, err error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(attrs), &m); err != nil {
		return target, false, fmt.Errorf("invalid work attributes: %w", err)
	}
	raw, marked := m["comic_issue"]
	if !marked {
		return target, false, nil
	}
	if string(raw) == "null" || json.Unmarshal(raw, &target) != nil || ValidateComicIssue(target) != nil {
		return ComicIssueTarget{}, true, fmt.Errorf("invalid explicit comic issue target")
	}
	target.Series = strings.TrimSpace(target.Series)
	return target, true, nil
}

// ValidateComicIssue checks the supported bounds and character set of an issue target.
func ValidateComicIssue(target ComicIssueTarget) error {
	if strings.TrimSpace(target.Series) == "" || len(target.Series) > 200 || hasNonASCII(target.Series) || len(comicWords.FindAllString(target.Series, -1)) == 0 || target.Number <= 0 || target.Number > 9999 || target.Year < 1800 || target.Year > 2199 {
		return fmt.Errorf("comic issue requires a series, issue number and publication year")
	}
	return nil
}

// Until Unicode name matching is defined, rejecting unsupported scripts is
// safer than silently discarding characters and matching another series.
func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return true
		}
	}
	return false
}

// ComicIssueKey is a distinct, stable identity; ordinary books never use it.
func ComicIssueKey(target ComicIssueTarget) (string, error) {
	if err := ValidateComicIssue(target); err != nil {
		return "", err
	}
	series := strings.ToLower(strings.Join(strings.Fields(target.Series), " "))
	b := fmt.Sprintf("%s\x00%d\x00%d", series, target.Number, target.Year)
	return fmt.Sprintf("comic-issue:%x", sha256.Sum256([]byte(b))), nil
}

// ComicIssueMatcher matches a bounded, explicit comic issue target.
type ComicIssueMatcher struct {
	target ComicIssueTarget
	re     *regexp.Regexp
}

// NewComicIssueMatcher compiles the bounded pattern once per batch.
func NewComicIssueMatcher(target ComicIssueTarget) (*ComicIssueMatcher, error) {
	if err := ValidateComicIssue(target); err != nil {
		return nil, err
	}
	words := comicWords.FindAllString(target.Series, -1)
	parts := make([]string, len(words))
	for i, word := range words {
		parts[i] = regexp.QuoteMeta(word)
	}
	series := strings.Join(parts, `[^[:alnum:]]+`)
	// Require the series at the start: accepting it as a suffix would confuse
	// "Alien" with "Predator vs Alien" or "The Art of Alien".
	pattern := `(?i)^` + series + `[^[:alnum:]]+(?:issue[^[:alnum:]]*)?#?0*` + strconv.Itoa(target.Number) + `(?:$|[^[:alnum:]])`
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	return &ComicIssueMatcher{target: target, re: re}, nil
}

// ComicIssueMatchesName reports whether the name identifies the target issue.
func ComicIssueMatchesName(target ComicIssueTarget, name string) bool {
	m, err := NewComicIssueMatcher(target)
	return err == nil && m.MatchesName(name)
}

// MatchesName requires the series, one issue number and its publication year.
func (m *ComicIssueMatcher) MatchesName(name string) bool {
	if len(name) > 4096 || hasNonASCII(name) {
		return false
	}
	loc := m.re.FindStringIndex(name)
	if loc == nil {
		return false
	}
	// Refuse a range or a second issue (003-005, 003.5, 003 #4) rather
	// than guessing. A four-digit publication year is allowed.
	if loc[1] > 0 && loc[1] < len(name) && comicAmbiguousSuffix.MatchString(name[loc[1]-1:]) {
		return false
	}
	if comicFourDigitRange.MatchString(name[loc[1]-1:]) {
		return false
	}
	// Also reject a second issue after intervening text or a publication year.
	// A 4-digit year alone is not an issue and is ignored by this test.
	extra := name[loc[1]:]
	// A parenthesized cover count describes one issue, not another issue.
	// Strip only that exact form before checking for further issue numbers;
	// year checks below still inspect the original name.
	withoutCoverCount := comicCoverCount.ReplaceAllString(extra, " ")
	if comicExtraNumber.MatchString(withoutCoverCount) || comicExtraLongNumber.MatchString(withoutCoverCount) || comicExtraIssueSuffix.MatchString(withoutCoverCount) || comicExtraVolume.MatchString(withoutCoverCount) || comicExtraMarkedIssue.MatchString(extra) {
		return false
	}
	// The same series and issue number can be republished in multiple years.
	// Require independent positive year evidence after the issue token, and
	// reject conflicting publication years rather than guessing an edition.
	suffix := name[loc[1]-1:]
	seenYear := false
	alnum := func(b byte) bool { return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }
	for _, pos := range comicYear.FindAllStringIndex(suffix, -1) {
		if pos[0] > 0 && alnum(suffix[pos[0]-1]) || pos[1] < len(suffix) && alnum(suffix[pos[1]]) {
			continue
		}
		if seenYear || suffix[pos[0]:pos[1]] != strconv.Itoa(m.target.Year) {
			return false
		}
		seenYear = true
	}
	return seenYear
}

// ComicIssueMatchesFile requires a comic archive filename, not its enclosing
// directory, to identify the target. This is filename evidence, not content
// authentication: a deliberately mislabeled archive cannot be detected here.
func ComicIssueMatchesFile(target ComicIssueTarget, name string) bool {
	m, err := NewComicIssueMatcher(target)
	return err == nil && m.MatchesFile(name)
}

// MatchesFile requires a matching comic archive basename.
func (m *ComicIssueMatcher) MatchesFile(name string) bool {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	dot := strings.LastIndexByte(name, '.')
	if dot < 0 {
		return false
	}
	switch strings.ToLower(name[dot:]) {
	case ".cbz", ".cbr", ".cb7", ".cbt":
		return m.MatchesName(name[:dot])
	default:
		return false
	}
}
