package platforms

import (
	"slices"
	"strings"
)

// threadDivider is the line written between two posts. The blank lines around
// it keep "***" a thematic break: right under a paragraph line, "---" would
// read as a heading underline instead.
const threadDivider = "\n\n***\n\n"

// InsertThreadBreaks turns a body into a thread body by writing a divider line
// wherever SplitThreadSpans would end a post, keeping the author's words. The
// whitespace at a break gives way to the divider, so a cut between two
// sentences of one paragraph leaves them in separate paragraphs.
//
// A body that already has divider lines keeps them: only a post still longer
// than limit gets extra dividers, inside its own text. A limit <= 0 returns
// content unchanged.
//
// Each post is cut from content as written. Two cases write it as it publishes
// instead: its written text is over limit, which happens when the split counted
// runs of whitespace as one; or the split cut a word that has Markdown in it,
// whose written halves would leave its markers unmatched.
func InsertThreadBreaks(content string, limit int) string {
	if limit <= 0 {
		return content
	}
	if !HasThreadBreaks(content) {
		return autoBreaks(content, limit)
	}
	runes := []rune(content)
	var b strings.Builder
	last := 0
	for _, s := range SplitThreadSpans(content, limit) {
		if VisibleLen(s.Content) <= limit {
			continue
		}
		b.WriteString(string(runes[last:s.Start]))
		b.WriteString(autoBreaks(string(runes[s.Start:s.End]), limit))
		last = s.End
	}
	b.WriteString(string(runes[last:]))
	return b.String()
}

// autoBreaks writes a divider at each cut the auto split makes in a body with
// no divider lines.
func autoBreaks(content string, limit int) string {
	spans := SplitThreadSpans(content, limit)
	// One post is left as written unless only its runs of whitespace,
	// which the split counted as one, take it over the limit.
	if len(spans) == 0 || len(spans) == 1 && VisibleLen(content) <= limit {
		return content
	}
	runes := []rune(content)
	posts := make([]string, len(spans))
	for i, s := range spans {
		posts[i] = string(runes[s.Start:s.End])
		if VisibleLen(posts[i]) > limit || !sameWords(posts[i], s.Content) {
			posts[i] = s.Content
		}
	}
	return string(runes[:spans[0].Start]) + strings.Join(posts, threadDivider) + string(runes[spans[len(spans)-1].End:])
}

// sameWords reports whether a and b differ only in whitespace.
func sameWords(a, b string) bool {
	return slices.Equal(strings.Fields(a), strings.Fields(b))
}
