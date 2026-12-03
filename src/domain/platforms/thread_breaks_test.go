package platforms

import (
	"slices"
	"strings"
	"testing"
)

// withoutDividers drops a body's divider lines, leaving its words.
func withoutDividers(body string) []string {
	var words []string
	for line := range strings.Lines(body) {
		if !isRuleLine(strings.TrimSpace(line)) {
			words = append(words, strings.Fields(line)...)
		}
	}
	return words
}

// checkThreadBody asserts that got is content as a thread within limit: at
// least two posts, each within limit, the same words, and nothing left to split.
func checkThreadBody(t *testing.T, content, got string, limit int) {
	t.Helper()
	segs := SplitThread(got, limit)
	if len(segs) < 2 {
		t.Fatalf("want a thread, got %d posts from %q", len(segs), got)
	}
	for i, s := range segs {
		if n := VisibleLen(s.Content); n > limit {
			t.Errorf("post %d is %d characters, over %d: %q", i, n, limit, s.Content)
		}
	}
	if want, have := withoutDividers(content), withoutDividers(got); !slices.Equal(want, have) {
		t.Errorf("words changed:\nwant %q\ngot  %q", want, have)
	}
	if again := InsertThreadBreaks(got, limit); again != got {
		t.Errorf("a second pass changed the body:\n%q\n%q", got, again)
	}
}

func TestInsertThreadBreaks_Paragraphs(t *testing.T) {
	para := strings.Repeat("Each sentence here is short. ", 10) // 290 characters
	content := strings.TrimSpace(para) + "\n\n" + strings.TrimSpace(para) + "\n\n" + strings.TrimSpace(para)
	if n := len([]rune(content)); n < 850 {
		t.Fatalf("fixture too short: %d", n)
	}
	got := InsertThreadBreaks(content, 500)
	checkThreadBody(t, content, got, 500)
	// Paragraph breaks are where the dividers go; the paragraphs stay whole.
	want := strings.TrimSpace(para) + threadDivider + strings.TrimSpace(para) + threadDivider + strings.TrimSpace(para)
	if got != want {
		t.Errorf("want\n%q\ngot\n%q", want, got)
	}
}

func TestInsertThreadBreaks_SentencesOfOneParagraph(t *testing.T) {
	content := strings.TrimSpace(strings.Repeat("A sentence of a long paragraph goes on. ", 25))
	got := InsertThreadBreaks(content, 280)
	checkThreadBody(t, content, got, 280)
	if strings.Contains(got, ". \n") || strings.Contains(got, "\n A") {
		t.Errorf("the space at a cut should give way to the divider: %q", got)
	}
}

func TestInsertThreadBreaks_KeepsMarkdownAndFormatting(t *testing.T) {
	first := "**Launch day.** We shipped the thing.\n- one\n- two"
	content := first + "\n\n" + strings.TrimSpace(strings.Repeat("More words to read. ", 20))
	got := InsertThreadBreaks(content, 280)
	checkThreadBody(t, content, got, 280)
	if !strings.HasPrefix(got, first+threadDivider) {
		t.Errorf("the first post should be kept as written: %q", got)
	}
}

func TestInsertThreadBreaks_ShortBodyUnchanged(t *testing.T) {
	content := "  Short enough for one post.  "
	if got := InsertThreadBreaks(content, 280); got != content {
		t.Errorf("want unchanged, got %q", got)
	}
}

func TestInsertThreadBreaks_UnknownLimitUnchanged(t *testing.T) {
	content := strings.Repeat("word ", 200)
	if got := InsertThreadBreaks(content, 0); got != content {
		t.Errorf("want unchanged, got %q", got)
	}
}

func TestInsertThreadBreaks_KeepsExistingDividers(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("This part runs long. ", 20)) // 419 characters
	content := "Opening post.\n\n***\n\n" + long + "\n\n---\n\nClosing post."
	got := InsertThreadBreaks(content, 280)
	checkThreadBody(t, content, got, 280)
	if !strings.HasPrefix(got, "Opening post.\n\n***\n\n") || !strings.HasSuffix(got, "\n\n---\n\nClosing post.") {
		t.Errorf("the author's dividers and short posts should be untouched: %q", got)
	}
	if n := len(SplitThread(got, 280)); n != 4 {
		t.Errorf("want the long post split in two, 4 posts in all; got %d", n)
	}
}

// A post over the limit only by its runs of spaces is written as it
// publishes, so it fits.
func TestInsertThreadBreaks_WhitespaceOverLimit(t *testing.T) {
	content := "Opening.\n\n***\n\na" + strings.Repeat(" ", 300) + "b"
	got := InsertThreadBreaks(content, 280)
	if want := "Opening.\n\n***\n\na b"; got != want {
		t.Errorf("want %q, got %q", want, got)
	}
}

func TestInsertThreadBreaks_DividersAlreadyWithinLimitUnchanged(t *testing.T) {
	content := "One.\n***\nTwo."
	if got := InsertThreadBreaks(content, 280); got != content {
		t.Errorf("want unchanged, got %q", got)
	}
}

func TestInsertThreadBreaks_LongWordIsCut(t *testing.T) {
	url := "https://example.com/" + strings.Repeat("a", 300)
	content := "Read this: " + url
	got := InsertThreadBreaks(content, 280)
	segs := SplitThread(got, 280)
	if len(segs) < 2 {
		t.Fatalf("want a thread, got %q", got)
	}
	// The URL is cut where the split cut it; every character survives.
	if joined := strings.Join(withoutDividers(got), ""); joined != "Readthis:"+url {
		t.Errorf("the URL's characters should all survive: %q", got)
	}
	for i, s := range segs {
		if n := VisibleLen(s.Content); n > 280 {
			t.Errorf("post %d is %d characters", i, n)
		}
	}
}

func TestInsertThreadBreaks_CRLF(t *testing.T) {
	para := strings.TrimSpace(strings.Repeat("Line ending test. ", 12))
	content := para + "\r\n\r\n" + para
	got := InsertThreadBreaks(content, 280)
	checkThreadBody(t, content, got, 280)
}
