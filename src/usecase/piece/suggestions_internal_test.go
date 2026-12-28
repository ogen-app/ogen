package piece

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

// The similarity thresholds are inclusive and need enough words each side.
func TestReasonsForAtTheThresholds(t *testing.T) {
	g := func(title, body string) gist { return newGist(candidate{Title: title, Content: body}, nil) }
	for _, tc := range []struct {
		name string
		a, b gist
		want []string
	}{
		// {alpha, beta, gamma} of {alpha, beta, gamma, delta, epsilon}: 3/5 = 0.6.
		{"title at 0.6", g("alpha beta gamma", ""), g("alpha beta gamma delta epsilon", ""), []string{ReasonSimilarTitle}},
		// 3/6 = 0.5.
		{"title below 0.6", g("alpha beta gamma", ""), g("alpha beta gamma delta epsilon zeta", ""), nil},
		{"one-word titles never match", g("launch", ""), g("launch day", ""), nil},
		{"empty titles never match", g("", ""), g("", ""), nil},
		// Openings {one, two, three, four} of {one, two, three, four, five, six, seven, eight}: 4/8 = 0.5.
		{"opening at 0.5", g("x", "one two three four. Rest"), g("y", "one two three four five six seven eight"), []string{ReasonSimilarOpening}},
		// 4/9.
		{"opening below 0.5", g("x", "one two three four"), g("y", "one two three four five six seven eight nine"), nil},
		{"openings need four words", g("x", "one two three"), g("y", "one two three"), nil},
		{"same title once normalised", g("Launch **Day**", ""), g("launch   day", ""), []string{ReasonSameTitle}},
	} {
		if got := reasonsFor(tc.a, tc.b, false); !slices.Equal(got, tc.want) {
			t.Errorf("%s: reasons = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Long texts are compared whole: titles alike for their first 160 runes are
// not the same title, and an opening keeps up to 200 runes.
func TestLongTextsAreComparedWhole(t *testing.T) {
	prefix := strings.Repeat("word ", 34) // 170 runes
	a := newGist(candidate{Title: prefix + "ends one way"}, nil)
	b := newGist(candidate{Title: prefix + "ends quite another"}, nil)
	if slices.Contains(reasonsFor(a, b, false), ReasonSameTitle) {
		t.Errorf("titles differing after 170 runes read as the same title")
	}
	body := strings.Repeat("x", 190) + " tail end and more past the limit"
	if got := opening(candidate{Content: body}); utf8.RuneCountInString(got) != maxOpeningRunes || strings.Contains(got, "…") {
		t.Errorf("opening = %d runes %q, want the first 200 without an ellipsis", utf8.RuneCountInString(got), got)
	}
}

func TestNormalizeTitleStripsThePlatformSuffix(t *testing.T) {
	suffixes := []string{" (linkedin)", " (x (twitter))"}
	for in, want := range map[string]string{
		"Launch day (LinkedIn)":    "launch day",
		"Launch day (X (Twitter))": "launch day",
		"Launch day (beta)":        "launch day (beta)",
		"  *Launch*   day ":        "launch day",
	} {
		if got := normalizeTitle(in, suffixes); got != want {
			t.Errorf("normalizeTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
