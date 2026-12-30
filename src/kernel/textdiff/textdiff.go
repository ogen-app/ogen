// Package textdiff says how a text's lines changed: each run of lines
// rewritten, removed or added, so a client can strike the old above the new.
package textdiff

import (
	"slices"
	"strings"
)

// MaxLines is the most lines a side is compared by; a longer text reads as
// one change of the whole.
const MaxLines = 400

// Change is a run of lines rewritten: Before the lines it had, After the
// lines it has now. Before is empty for lines added, After for lines
// removed; a blank line is "", so adding one and removing one differ.
// At is the index in the new text's lines where After starts, or where the
// lines were when After is empty; -1 for the one change of the whole past
// MaxLines. JSON leaves it out, so a writer given changes reads them as
// before.
type Change struct {
	Before []string `json:"before"`
	After  []string `json:"after"`
	At     int      `json:"-"`
}

// Lines is how after's lines differ from before's, in order: the lines
// they share are left out. nil when the texts are the same.
func Lines(before, after string) []Change {
	if before == after {
		return nil
	}
	a, b := split(before), split(after)
	if len(a) > MaxLines || len(b) > MaxLines {
		return []Change{{Before: lines(a), After: lines(b), At: -1}}
	}
	// keep[i][j] is the length of the longest run a[i:] and b[j:] share.
	keep := make([][]int, len(a)+1)
	for i := range keep {
		keep[i] = make([]int, len(b)+1)
	}
	for i, line := range slices.Backward(a) {
		for j, other := range slices.Backward(b) {
			if line == other {
				keep[i][j] = keep[i+1][j+1] + 1
			} else {
				keep[i][j] = max(keep[i+1][j], keep[i][j+1])
			}
		}
	}
	var out []Change
	var was, now []string
	i, j := 0, 0
	// A run's new lines are b's lines just before j: a shared line flushes
	// the run before it.
	flush := func() {
		if len(was) > 0 || len(now) > 0 {
			out = append(out, Change{Before: lines(was), After: lines(now), At: j - len(now)})
			was, now = nil, nil
		}
	}
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			flush()
			i, j = i+1, j+1
		case j < len(b) && (i == len(a) || keep[i][j+1] >= keep[i+1][j]):
			now = append(now, b[j])
			j++
		default:
			was = append(was, a[i])
			i++
		}
	}
	flush()
	return slices.Clip(out)
}

// MaxShown is the most non-blank lines, struck and new together, an edit's
// runs show; MaxRewriteShown is the most when the edit rewrote over half of
// the text.
const (
	MaxShown        = 10
	MaxRewriteShown = 4
)

// Targeted is Lines for a reader to check an edit by: nil when its runs
// show more than MaxShown lines, or more than MaxRewriteShown when it
// rewrote over half of before's non-blank lines. A change that large reads
// in the text itself, not struck above it.
func Targeted(before, after string) []Change {
	changes := Lines(before, after)
	struck, shown := 0, 0
	for _, c := range changes {
		n := nonBlank(c.Before)
		struck += n
		shown += n + nonBlank(c.After)
	}
	limit := MaxShown
	if 2*struck > nonBlank(split(before)) {
		limit = MaxRewriteShown
	}
	if shown > limit {
		return nil
	}
	return changes
}

// nonBlank is how many of l hold more than whitespace.
func nonBlank(l []string) int {
	n := 0
	for _, line := range l {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

// lines is l as a change's side: empty, never nil, so it reads [] and not
// null.
func lines(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}

// split is s's lines; none for an empty text.
func split(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
