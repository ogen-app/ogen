package platforms

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

func segContents(segs models.ThreadSegments) []string {
	out := make([]string, len(segs))
	for i, s := range segs {
		out[i] = s.Content
	}
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestSplitThread_ManualDelimiter(t *testing.T) {
	got := segContents(SplitThread("Root msg\n\n---\n\nReply msg", 280))
	want := []string{"Root msg", "Reply msg"}
	if !equalStrings(got, want) {
		t.Errorf("manual split: want %q, got %q", want, got)
	}
}

func TestSplitThread_ManualIgnoresLimit(t *testing.T) {
	// Manual delimiters win even when a segment exceeds the limit — the author
	// is in control; validateThread reports the over-limit segment later.
	long := strings.Repeat("a", 400)
	got := segContents(SplitThread(long+"\n---\nshort", 280))
	want := []string{long, "short"}
	if !equalStrings(got, want) {
		t.Errorf("manual over-limit: want 2 segments (first len %d), got %q", len(long), got)
	}
}

func TestSplitThread_ManualEdges(t *testing.T) {
	cases := map[string]struct {
		in   string
		want []string
	}{
		"consecutive delimiters": {"A\n---\n---\nB", []string{"A", "B"}},
		"leading delimiter":      {"---\nA\n---\nB", []string{"A", "B"}},
		"trailing delimiter":     {"A\n---\nB\n---", []string{"A", "B"}},
		"five hyphens":           {"A\n-----\nB", []string{"A", "B"}},
		"spaced delimiter":       {"A\n  ---  \nB", []string{"A", "B"}},
		"only one non-empty":     {"A\n---\n   ", []string{"A"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := segContents(SplitThread(tc.in, 280))
			if !equalStrings(got, tc.want) {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestSplitThread_ManualMultilineSegment(t *testing.T) {
	got := segContents(SplitThread("line1\nline2\n---\nlineB", 280))
	want := []string{"line1\nline2", "lineB"}
	if !equalStrings(got, want) {
		t.Errorf("multiline segment: want %q, got %q", want, got)
	}
}

func TestSplitThread_ManualCRLF(t *testing.T) {
	got := segContents(SplitThread("A\r\n---\r\nB", 280))
	want := []string{"A", "B"}
	if !equalStrings(got, want) {
		t.Errorf("CRLF split: want %q, got %q", want, got)
	}
}

func TestSplitThread_AutoUnderLimitSingleSegment(t *testing.T) {
	// No delimiter and within the limit → one segment. validateThread will
	// reject the single-message "thread" downstream; that's intended.
	got := segContents(SplitThread("just a short post", 280))
	if len(got) != 1 || got[0] != "just a short post" {
		t.Errorf("under-limit: want single segment, got %q", got)
	}
}

func TestSplitThread_AutoParagraphPacking(t *testing.T) {
	// Two 4-char paragraphs pack together under a 10-char limit; the third
	// paragraph would overflow, so it starts a new segment.
	got := segContents(SplitThread("aaaa\n\nbbbb\n\ncccc", 10))
	want := []string{"aaaa\n\nbbbb", "cccc"}
	if !equalStrings(got, want) {
		t.Errorf("paragraph packing: want %q, got %q", want, got)
	}
}

func TestSplitThread_AutoLinePreservesNewlines(t *testing.T) {
	// An over-limit, delimiter-free paragraph is broken on its own single
	// newlines first (line level), so surviving lines keep their newline rather
	// than being flattened to spaces by the sentence/word fallback.
	got := segContents(SplitThread("aaa\nbbb\nccc", 7))
	want := []string{"aaa\nbbb", "ccc"}
	if !equalStrings(got, want) {
		t.Errorf("line packing: want %q, got %q", want, got)
	}
}

func TestSplitThread_AutoSentenceSplit(t *testing.T) {
	got := segContents(SplitThread("This is one. This is two. This is three.", 20))
	want := []string{"This is one.", "This is two.", "This is three."}
	if !equalStrings(got, want) {
		t.Errorf("sentence split: want %q, got %q", want, got)
	}
}

func TestSplitThread_AutoWordAndHardCut(t *testing.T) {
	// A single word longer than the limit is hard-cut into limit-sized pieces.
	got := segContents(SplitThread("abcdefghij", 5))
	want := []string{"abcde", "fghij"}
	if !equalStrings(got, want) {
		t.Errorf("hard cut: want %q, got %q", want, got)
	}

	// Words pack greedily on spaces up to the limit.
	got = segContents(SplitThread("aa bb cc dd", 5))
	want = []string{"aa bb", "cc dd"}
	if !equalStrings(got, want) {
		t.Errorf("word packing: want %q, got %q", want, got)
	}
}

func TestSplitThread_AutoExactAtLimit(t *testing.T) {
	got := segContents(SplitThread("aaaaa\n\nbbbbb", 5))
	want := []string{"aaaaa", "bbbbb"}
	if !equalStrings(got, want) {
		t.Errorf("exact-at-limit: want %q, got %q", want, got)
	}
}

func TestSplitThread_UnknownLimitSingleSegment(t *testing.T) {
	// limit <= 0 (draft without a platform) → the whole body is one segment,
	// so manual authoring still works but auto-packing is deferred.
	got := segContents(SplitThread("a fairly long body with several words", 0))
	if len(got) != 1 {
		t.Errorf("unknown limit: want single segment, got %q", got)
	}
}

func TestSplitThread_Empty(t *testing.T) {
	if segs := SplitThread("   \n  \n", 280); len(segs) != 0 {
		t.Errorf("whitespace-only: want no segments, got %q", segContents(segs))
	}
	if segs := SplitThread("", 280); len(segs) != 0 {
		t.Errorf("empty: want no segments, got %q", segContents(segs))
	}
}

func TestSplitThread_StarAndUnderscoreDelimiters(t *testing.T) {
	// CON-284 defect 1: the BlockNote composer serialises a divider as "***"
	// (and "___"), never "---", so the delimiter detection has to accept every
	// Markdown thematic break — not just hyphens — or an authored break silently
	// collapses into one long message.
	cases := map[string]struct {
		in   string
		want []string
	}{
		"triple star":       {"One\n\n***\n\nTwo", []string{"One", "Two"}},
		"triple underscore": {"One\n\n___\n\nTwo", []string{"One", "Two"}},
		"spaced stars":      {"A\n* * *\nB", []string{"A", "B"}},
		"five stars":        {"A\n*****\nB", []string{"A", "B"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := segContents(SplitThread(tc.in, 280)); !equalStrings(got, tc.want) {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestSplitThread_NonRuleMarkersDontSplit(t *testing.T) {
	// A line with mixed markers or other characters is content, not a delimiter,
	// so a short body containing one stays a single (auto-mode) segment.
	for _, in := range []string{"A\n-*-\nB", "**bold** line\nmore text"} {
		if got := segContents(SplitThread(in, 280)); len(got) != 1 {
			t.Errorf("%q: want single segment (no rule match), got %q", in, got)
		}
	}
}

func TestSplitThread_AutoDoesNotCutThroughMarkup(t *testing.T) {
	// CON-284 defect 2: a bold run whose VISIBLE length fits the limit must not be
	// cut. Under the old raw-rune count "**" + 280×a + "**" was 284 > 280 and got
	// hard-cut, leaving an unclosed "**" in one segment and an orphan "**" in the
	// next. Measured by flattened length it is 280 <= 280, so it stays one intact
	// segment (which validateThread then rejects as a one-message thread — correct).
	body := "**" + strings.Repeat("a", 280) + "**"
	got := segContents(SplitThread(body, 280))
	if len(got) != 1 || got[0] != body {
		t.Fatalf("bold run was split/cut: got %q", got)
	}
}

func TestSplitThread_AutoPacksByVisibleLength(t *testing.T) {
	// Two bold words, each visible length 3. Their raw forms are 7 chars, but
	// packing counts the flattened length, so each is a legal single-word segment
	// with its markup intact — never hard-cut mid-marker. Joined they'd be "one
	// two" (7 visible) > 6, so they land in separate segments.
	got := segContents(SplitThread("**one** **two**", 6))
	want := []string{"**one**", "**two**"}
	if !equalStrings(got, want) {
		t.Errorf("visible-length packing: want %q, got %q", want, got)
	}
}

func TestSplitThread_HardCutFlattensMarkup(t *testing.T) {
	// A single word longer than the visible limit is hard-cut. It must be
	// flattened first, or the cut lands mid-marker and each piece (its own thread
	// message) publishes an unmatched "**" literally. "**aaaaaaaaaa**" (visible 10)
	// at limit 5 → two clean 5-rune pieces, no stray markers.
	got := segContents(SplitThread("**"+strings.Repeat("a", 10)+"**", 5))
	want := []string{"aaaaa", "aaaaa"}
	if !equalStrings(got, want) {
		t.Fatalf("hard-cut through markup: want %q, got %q", want, got)
	}
	for _, s := range got {
		if strings.ContainsAny(s, "*_") {
			t.Errorf("segment carries an unmatched Markdown marker: %q", s)
		}
	}
}

func TestSplitThread_AutoNeverExceedsLimit(t *testing.T) {
	limit := 40
	body := strings.Repeat("Lorem ipsum dolor sit amet. ", 30) +
		"\n\n" + strings.Repeat("x", 55) + " tail words here to spread things out"
	for _, s := range SplitThread(body, limit) {
		if n := utf8.RuneCountInString(s.Content); n > limit {
			t.Errorf("segment exceeds limit %d: %d runes: %q", limit, n, s.Content)
		}
	}
}

// spanSources returns the runes of content each span covers.
func spanSources(content string, spans []SegmentSpan) []string {
	runes := []rune(content)
	out := make([]string, len(spans))
	for i, s := range spans {
		out[i] = string(runes[s.Start:s.End])
	}
	return out
}

func spanBreaks(spans []SegmentSpan) []ThreadBreak {
	out := make([]ThreadBreak, len(spans))
	for i, s := range spans {
		out[i] = s.Break
	}
	return out
}

func TestSplitThreadSpans(t *testing.T) {
	cases := map[string]struct {
		in      string
		limit   int
		sources []string
		breaks  []ThreadBreak
	}{
		"dividers": {
			in: "Root msg\n\n***\n\nReply one\n---\nReply two", limit: 280,
			sources: []string{"Root msg", "Reply one", "Reply two"},
			breaks:  []ThreadBreak{BreakDivider, BreakDivider, BreakEnd},
		},
		"leading, doubled and trailing dividers": {
			in: "***\nA\n***\n***\nB\n***\n", limit: 280,
			sources: []string{"A", "B"},
			breaks:  []ThreadBreak{BreakDivider, BreakEnd},
		},
		"divider body with an over-limit post stays one post": {
			in: strings.Repeat("a", 12) + "\n***\nshort", limit: 5,
			sources: []string{strings.Repeat("a", 12), "short"},
			breaks:  []ThreadBreak{BreakDivider, BreakEnd},
		},
		"auto paragraphs": {
			in: "aaaa\n\nbbbb\n\ncccc", limit: 10,
			sources: []string{"aaaa\n\nbbbb", "cccc"},
			breaks:  []ThreadBreak{BreakAuto, BreakEnd},
		},
		"auto sentences": {
			in: "This is one.  This is two. This is three.", limit: 20,
			sources: []string{"This is one.", "This is two.", "This is three."},
			breaks:  []ThreadBreak{BreakAuto, BreakAuto, BreakEnd},
		},
		"auto words keep the source whitespace": {
			in: "aa  bb cc\tdd", limit: 5,
			sources: []string{"aa  bb", "cc\tdd"},
			breaks:  []ThreadBreak{BreakAuto, BreakEnd},
		},
		"auto hard cut": {
			in: "  abcdefghij", limit: 4,
			sources: []string{"abcd", "efgh", "ij"},
			breaks:  []ThreadBreak{BreakAuto, BreakAuto, BreakEnd},
		},
		"single post": {
			in: "  just a short post\n", limit: 280,
			sources: []string{"just a short post"},
			breaks:  []ThreadBreak{BreakEnd},
		},
		"offsets count runes, not bytes": {
			in: "😀 héllo\n***\nçà va 🎉", limit: 280,
			sources: []string{"😀 héllo", "çà va 🎉"},
			breaks:  []ThreadBreak{BreakDivider, BreakEnd},
		},
		"offsets point into the CRLF body as sent": {
			in: "A\r\nB\r\n***\r\nC", limit: 280,
			sources: []string{"A\r\nB", "C"},
			breaks:  []ThreadBreak{BreakDivider, BreakEnd},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			spans := SplitThreadSpans(tc.in, tc.limit)
			if got := spanSources(tc.in, spans); !equalStrings(got, tc.sources) {
				t.Errorf("sources: want %q, got %q", tc.sources, got)
			}
			if got := spanBreaks(spans); !slices.Equal(got, tc.breaks) {
				t.Errorf("breaks: want %v, got %v", tc.breaks, got)
			}
			want := segContents(SplitThread(tc.in, tc.limit))
			if len(want) != len(spans) {
				t.Fatalf("SplitThreadSpans gave %d posts, SplitThread %d", len(spans), len(want))
			}
			for i, s := range spans {
				if s.Content != want[i] {
					t.Errorf("post %d: SplitThreadSpans content %q, SplitThread %q", i, s.Content, want[i])
				}
				if i > 0 && s.Start < spans[i-1].End {
					t.Errorf("post %d starts at %d, before post %d ends at %d", i, s.Start, i-1, spans[i-1].End)
				}
			}
		})
	}
}

func TestSplitThreadSpans_HardCutThroughMarkupSharesOutTheWord(t *testing.T) {
	// A flattened word's pieces don't match its raw text, so their spans share
	// out the raw word instead: contiguous, in order, and covering all of it.
	in := "lead **" + strings.Repeat("a", 10) + "**"
	spans := SplitThreadSpans(in, 5)
	if len(spans) != 3 {
		t.Fatalf("want 3 posts, got %+v", spans)
	}
	word := spans[1:]
	if word[0].Start != len("lead ") || word[0].End != word[1].Start || word[1].End != utf8.RuneCountInString(in) {
		t.Errorf("spans don't share out the word: %+v", word)
	}
}

func TestSplitThread_DividerInFencedCodeIsContent(t *testing.T) {
	// A YAML "---" inside a fence publishes as written, so only the divider
	// outside the fence breaks the thread.
	in := "Config:\n```yaml\n---\nkey: v\n```\n***\nReply"
	got := segContents(SplitThread(in, 280))
	want := []string{"Config:\n```yaml\n---\nkey: v\n```", "Reply"}
	if !equalStrings(got, want) {
		t.Errorf("want %q, got %q", want, got)
	}
}

func TestHasThreadBreaks(t *testing.T) {
	for in, want := range map[string]bool{
		"A\n***\nB":        true,
		"A\r\n---\r\nB":    true,
		"A\n_ _ _":         true,
		"**bold** line":    false,
		"A\n-*-\nB":        false,
		"one line, no ---": false,

		"```yaml\n---\nkey: v\n```":          false,
		"```yaml\r\n---\r\n```\r\nafter":     false,
		"~~~\n***\n~~~\nA\n***\nB":           true,
		"````\n```\n---\n````":               false,
		"```\nunclosed fence\n---\nstill in": false,
	} {
		if got := HasThreadBreaks(in); got != want {
			t.Errorf("HasThreadBreaks(%q) = %v, want %v", in, got, want)
		}
	}
}
