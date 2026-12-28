package piece

import (
	"slices"
	"testing"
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
