// Package textmatch compares short texts by their words: a deterministic
// matcher for near duplicates (ideas, posts that carry the same message), with
// no embeddings and no model call.
package textmatch

import (
	"slices"
	"strings"
	"unicode"
)

// Tokenize lowercases text, splits it on anything but letters and digits,
// drops stopwords and trims plurals, and returns the sorted unique words.
func Tokenize(text string) []string {
	var out []string
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, w := range words {
		if stopwords[w] {
			continue
		}
		out = append(out, singular(w))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// singular trims a simple English plural: stories → story, myths → myth.
// Short words and -ss/-us/-is endings are left alone.
func singular(w string) string {
	if len(w) <= 3 {
		return w
	}
	if stem, ok := strings.CutSuffix(w, "ies"); ok && len(stem) > 1 {
		return stem + "y"
	}
	for _, keep := range []string{"ss", "us", "is"} {
		if strings.HasSuffix(w, keep) {
			return w
		}
	}
	return strings.TrimSuffix(w, "s")
}

// Jaccard is |a∩b| / |a∪b| of two sorted, unique token lists.
func Jaccard(a, b []string) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	shared, i, j := 0, 0, 0
	for i < len(a) && j < len(b) {
		switch strings.Compare(a[i], b[j]) {
		case 0:
			shared++
			i++
			j++
		case -1:
			i++
		default:
			j++
		}
	}
	return float64(shared) / float64(len(a)+len(b)-shared)
}

// stopwords are English words too common to tell texts apart.
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true, "be": true, "but": true,
	"by": true, "can": true, "do": true, "for": true, "from": true, "has": true, "have": true, "how": true,
	"i": true, "in": true, "into": true, "is": true, "it": true, "its": true, "of": true, "on": true,
	"or": true, "our": true, "so": true, "that": true, "the": true, "their": true, "this": true, "to": true,
	"us": true, "was": true, "we": true, "what": true, "when": true, "why": true, "will": true, "with": true,
	"you": true, "your": true,
	// What an apostrophe leaves behind: founder's, don't, we'll.
	"s": true, "t": true, "d": true, "ll": true, "re": true, "ve": true, "m": true,
}
