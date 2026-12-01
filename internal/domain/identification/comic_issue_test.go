package identification

import (
	"strings"
	"testing"
)

func TestComicIssueTargetRequiresExplicitMetadata(t *testing.T) {
	for _, tc := range []struct {
		attrs       string
		marked, bad bool
	}{
		{`{"comic_issue":{"series":"Blade Runner 2019","number":3,"year":2019}}`, true, false},
		{`{"comic_issue":{"series":"Blade Runner 2019","number":3}}`, true, true},
		{`{"comic_issue":null}`, true, true},
		{`{}`, false, false},
	} {
		_, marked, err := ParseComicIssueTarget(tc.attrs)
		if marked != tc.marked || (err != nil) != tc.bad {
			t.Errorf("%q: marked=%v error=%v", tc.attrs, marked, err)
		}
	}
}

func TestComicIssueRejectsFourDigitRangeAsYear(t *testing.T) {
	target := ComicIssueTarget{Series: "Batman", Number: 1, Year: 2019}
	for _, name := range []string{"Batman 001-2019", "Batman 001-2019.cbr", "Batman 001 / 2019.cbr"} {
		if ComicIssueMatchesName(target, name) {
			t.Fatalf("accepted ambiguous range %q", name)
		}
	}
	if !ComicIssueMatchesFile(target, "Batman 001 (2019).cbr") {
		t.Fatal("rejected independent publication year")
	}
}

func TestComicIssueMatchesRequiresSeriesAndExactSingleIssue(t *testing.T) {
	target := ComicIssueTarget{Series: "Blade Runner 2019", Number: 3, Year: 2019}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Blade Runner 2019 003 (2019).cbr", true},
		{"Blade.Runner.2019.#3.(2019).cbz", true},
		{"Blade Runner 2019 issue 0003 (2019).cbz", true},
		{"Blade Runner 2019 003.cbr", false},
		{"Blade Runner 2019 003 (2020).cbr", false},
		{"Blade Runner 2019 003 (2019-2020).cbr", false},
		{"Blade Runner 2019 005 (2019).cbr", false},
		{"Blade Runner 2019 030 (2019).cbr", false},
		{"Blade Runner 2019 003-005 (2019).cbr", false},
		{"Blade Runner 2019 003.5 (2019).cbr", false},
		{"Blade Runner 2019 003 #4.cbr", false},
		{"Blade Runner 2019 003 (2019) 005.cbr", false},
		{"Blade Runner 2019 003 and 005.cbr", false},
		{"Blade Runner 2019 003 (2019) issue 005.cbr", false},
		{"Blade Runner 2019 003 (2019) #2019.cbr", false},
		{"Blade Runner 2029 003 (2019).cbr", false},
		{"Blade Runner 2019 Complete 003.cbr", false},
		{"Blade Runner 2019 (2019).cbr", false},
		{"003.cbr", false},
	} {
		if got := ComicIssueMatchesName(target, tc.name); got != tc.want {
			t.Errorf("%q: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestComicIssueRejectsUnsupportedUnicodeRatherThanDroppingCharacters(t *testing.T) {
	for _, series := range []string{"Café", "Cafe\u0301", "東京 2029"} {
		if err := ValidateComicIssue(ComicIssueTarget{Series: series, Number: 1, Year: 2021}); err == nil {
			t.Fatalf("accepted unsupported series %q", series)
		}
	}
	if ComicIssueMatchesName(ComicIssueTarget{Series: "Cafe", Number: 1, Year: 2021}, "Café 001 (2021).cbz") {
		t.Fatal("matched a different Unicode series")
	}
}

func TestComicIssueMatcherBoundsUntrustedNames(t *testing.T) {
	if _, err := NewComicIssueMatcher(ComicIssueTarget{Series: strings.Repeat("A", 201), Number: 1, Year: 2021}); err == nil {
		t.Fatal("accepted overlong series")
	}
	m, err := NewComicIssueMatcher(ComicIssueTarget{Series: "Alien", Number: 1, Year: 2021})
	if err != nil {
		t.Fatal(err)
	}
	if m.MatchesName("Alien 001 (2021) " + strings.Repeat("x", 4096)) {
		t.Fatal("accepted overlong candidate")
	}
}

func TestComicIssueRejectsOtherSeriesWithSameSuffix(t *testing.T) {
	target := ComicIssueTarget{Series: "Alien", Number: 1, Year: 2021}
	for _, name := range []string{"Predator vs Alien 001 (2021).cbr", "The Art of Alien 001 (2021).cbr", "Alien 001 (2021-2022).cbr"} {
		if ComicIssueMatchesName(target, name) {
			t.Fatalf("accepted unrelated or conflicting title %q", name)
		}
	}
}

func TestComicIssueCoverCountDoesNotMaskOtherIssues(t *testing.T) {
	target := ComicIssueTarget{Series: "Blade Runner 2019", Number: 3, Year: 2019}
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"Blade Runner 2019 003 (2019) (3 covers) (digital) (Son of Ultron-Empire) cbr", true},
		{"Blade Runner 2019 003 (2019) (3 covers) (digital) (Son of Ultron-Empire).cbr", true},
		{"Blade Runner 2019 003 (2019) (3 COVERS).cbr", true},
		{"Blade Runner 2019 005 (2019) (3 covers) (digital).cbr", false},
		{"Blade Runner 2019 003-005 (2019) (3 covers).cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 0005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 00005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 00005a.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 005a1.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) v005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) vol.005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 9999.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 2019.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) 005a.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) #005a.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) issue 005a.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) digital3.cbr", true},
		{"Blade Runner 2019 003 (2019) 005 (3 covers).cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers) #005.cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers-005).cbr", false},
		{"Blade Runner 2019 003 (2019) #(3 covers).cbr", false},
		{"Blade Runner 2019 003 (2020) (3 covers).cbr", false},
		{"Blade Runner 2019 003 (2019-2020) (3 covers).cbr", false},
		{"Blade Runner 2019 003 (3 covers).cbr", false},
		{"The Art of Blade Runner 2019 003 (2019) (3 covers).cbr", false},
		{"Blade Runner 2019 003 (2019) (3 covers 5).cbr", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ComicIssueMatchesName(target, tc.name); got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	target.Number = 5
	if !ComicIssueMatchesFile(target, "Blade Runner 2019 005 (2019) (3 covers) (digital) (Son of Ultron-Empire).cbr") {
		t.Fatal("matching issue 5 archive rejected")
	}
}
