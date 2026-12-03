package platforms

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ThreadBreak says why a thread post ends where it does.
type ThreadBreak string

const (
	// BreakDivider: the author's divider line follows the post.
	BreakDivider ThreadBreak = "divider"
	// BreakAuto: the splitter cut here to keep the post within the limit.
	BreakAuto ThreadBreak = "auto"
	// BreakEnd: the last post of the thread.
	BreakEnd ThreadBreak = "end"
)

// SegmentSpan is one thread post together with where it sits in the authored
// body. Start and End are rune offsets into the content given to
// SplitThreadSpans, End exclusive. They cover the post's own text, never a
// divider line, so the break lies between one span's End and the next one's
// Start; spans are in order and never overlap.
//
// Content is the post as it publishes, and it can differ from the runes at
// [Start, End) in two ways. The auto split re-joins the pieces it packs with a
// single space or newline, so whitespace between them is normalised. And a word
// too long for any post is flattened before it is cut (see hardCut), so its
// pieces' spans divide the raw word in proportion to their length rather than
// matching their text exactly.
type SegmentSpan struct {
	Content    string
	Start, End int
	Break      ThreadBreak
}

// SplitThread turns a single authored body into the ordered thread segments that
// the rest of the pipeline publishes: `posts.content` is the canonical draft
// (exactly what the author typed) and `thread_segments` is DERIVED from it here
// on every write.
//
// Two modes, chosen by the content itself:
//
//   - Manual — if the body contains any thematic-break delimiter line (three or
//     more of "-", "*" or "_" alone on a line — see isRuleLine), split on those
//     lines. The author is in explicit control of every break; perSegmentLimit is
//     ignored.
//   - Auto — with no delimiter present, greedily pack the body into segments each
//     at most perSegmentLimit characters long, breaking on the best available
//     boundary in priority order: paragraph (blank line) > line (single newline) >
//     sentence > word > hard cut. Length is measured after flattening Markdown
//     (VisibleLen), since the per-message limit governs what publishes, not the
//     syntax around it.
//
// perSegmentLimit is the platform's per-segment ceiling
// (TextConstraints.ContentLimitFor("thread") — X 280 / Threads 500). A limit <= 0
// means "unknown" (e.g. a draft saved before a platform is picked): auto mode then
// returns the whole body as one segment, and manual splitting still works. Every
// returned segment is trimmed and non-empty; a body that yields fewer than two
// segments is left as-is for validateThread to reject (a one-message body is not a
// thread).
func SplitThread(content string, perSegmentLimit int) models.ThreadSegments {
	spans := SplitThreadSpans(content, perSegmentLimit)
	segs := make(models.ThreadSegments, len(spans))
	for i, s := range spans {
		segs[i] = models.ThreadSegment{Content: s.Content}
	}
	return segs
}

// SplitThreadSpans splits like SplitThread and also reports where each post sits
// in content and why it ends there, so a composer can draw the breaks inside the
// body the author is editing.
func SplitThreadSpans(content string, perSegmentLimit int) []SegmentSpan {
	body, crs := normalizeNewlines(content)

	parts, brk := splitManual(body), BreakDivider
	if parts == nil {
		parts, brk = autoSplit(body, perSegmentLimit), BreakAuto
	}

	offsets := runeOffsets{body: body, crs: crs}
	spans := make([]SegmentSpan, 0, len(parts))
	for _, p := range parts {
		if p = p.trim(); p.text == "" {
			continue
		}
		start := offsets.at(p.start)
		spans = append(spans, SegmentSpan{Content: p.text, Start: start, End: offsets.at(p.end), Break: brk})
	}
	if n := len(spans); n > 0 {
		spans[n-1].Break = BreakEnd
	}
	return spans
}

// HasThreadBreaks reports whether content has a delimiter line, so
// SplitThread splits it at the author's breaks rather than by length.
func HasThreadBreaks(content string) bool {
	var fence codeFence
	for line := range strings.SplitSeq(content, "\n") {
		if isBreakLine(&fence, strings.TrimSuffix(line, "\r")) {
			return true
		}
	}
	return false
}

// isBreakLine reports whether the next line of a body is a delimiter. A rule
// inside fenced code is code (a YAML "---", say), which FlattenSocialText
// publishes as written, so it never breaks a thread.
func isBreakLine(fence *codeFence, line string) bool {
	delimiter, code := fence.next(line)
	return !delimiter && !code && isRuleLine(strings.TrimSpace(line))
}

// piece is a stretch of the body on its way to becoming a post: text is what it
// publishes and [start, end) is the byte range of the body it came from. A raw
// piece's text is exactly body[start:end]; a piece the auto split joined, or cut
// out of a flattened word, is not raw.
type piece struct {
	text       string
	start, end int
	raw        bool
}

// sub returns the raw piece for text[from:to] of a raw piece.
func (p piece) sub(from, to int) piece {
	return piece{text: p.text[from:to], start: p.start + from, end: p.start + to, raw: true}
}

// trim drops the whitespace around the text, and narrows a raw piece's range to
// match.
func (p piece) trim() piece {
	left := strings.TrimLeftFunc(p.text, unicode.IsSpace)
	text := strings.TrimRightFunc(left, unicode.IsSpace)
	if p.raw {
		p.start += len(p.text) - len(left)
		p.end = p.start + len(text)
	}
	p.text = text
	return p
}

// normalizeNewlines turns CRLF into LF so delimiter detection and per-line joins
// don't leave stray carriage returns inside a segment. crs lists, as byte offsets
// into the returned body, each "\n" whose "\r" was dropped, so that offsets can be
// mapped back to the content as submitted.
func normalizeNewlines(content string) (string, []int) {
	if !strings.Contains(content, "\r\n") {
		return content, nil
	}
	var b strings.Builder
	b.Grow(len(content))
	var crs []int
	for {
		before, after, found := strings.Cut(content, "\r\n")
		b.WriteString(before)
		if !found {
			return b.String(), crs
		}
		crs = append(crs, b.Len())
		b.WriteByte('\n')
		content = after
	}
}

// runeOffsets maps byte offsets into the normalised body to rune offsets into the
// content as submitted, adding back one rune per carriage return dropped before
// the offset. Spans arrive in order, so it resumes counting where the last call
// stopped.
type runeOffsets struct {
	body          string
	crs           []int
	byteAt, runes int
	crsBefore     int
}

func (o *runeOffsets) at(b int) int {
	if b < o.byteAt {
		o.byteAt, o.runes, o.crsBefore = 0, 0, 0
	}
	o.runes += utf8.RuneCountInString(o.body[o.byteAt:b])
	o.byteAt = b
	for o.crsBefore < len(o.crs) && o.crs[o.crsBefore] < b {
		o.crsBefore++
	}
	return o.runes + o.crsBefore
}

// isRuleLine reports whether a line (already trimmed of surrounding whitespace) is
// a thread delimiter: a Markdown thematic break — three or more of the SAME marker
// character ('-', '*' or '_'), alone on the line, with optional spaces between
// them (CommonMark §4.1). This is the horizontal rule the BlockNote composer
// inserts between messages; its serialiser emits "***" by default (mdast-util-to-
// markdown's rule:'*', ×3), so matching only hyphens — as R2 first shipped — split
// on a delimiter the editor never actually writes, and every authored break fell
// through into one long message. Mixed markers ("-*-") and any line with
// other characters ("**bold**") are not rules.
func isRuleLine(trimmed string) bool {
	var marker rune
	count := 0
	for _, r := range trimmed {
		switch r {
		case '-', '*', '_':
			if count == 0 {
				marker = r
			} else if r != marker {
				return false
			}
			count++
		case ' ', '\t':
			// interior spaces are allowed between markers ("- - -")
		default:
			return false
		}
	}
	return count >= 3
}

// splitManual splits on delimiter lines, or returns nil when the body has none
// (signalling the caller to fall back to auto mode). Pieces are returned untrimmed
// and possibly empty; SplitThreadSpans trims and drops empties, so consecutive /
// leading / trailing delimiters never produce empty segments. A piece ends before
// the newline that precedes its delimiter line.
func splitManual(body string) []piece {
	if !HasThreadBreaks(body) {
		return nil
	}
	whole := piece{text: body, end: len(body), raw: true}
	var parts []piece
	var fence codeFence
	start := 0
	for lineStart := 0; lineStart <= len(body); {
		lineEnd := len(body)
		if i := strings.IndexByte(body[lineStart:], '\n'); i >= 0 {
			lineEnd = lineStart + i
		}
		if isBreakLine(&fence, body[lineStart:lineEnd]) {
			parts = append(parts, whole.sub(start, max(start, lineStart-1)))
			start = min(lineEnd+1, len(body))
		}
		lineStart = lineEnd + 1
	}
	return append(parts, whole.sub(start, len(body)))
}

// autoSplit packs a delimiter-free body into <=limit-rune segments, preferring
// coarse boundaries and only descending to finer ones (line, sentence, word, hard
// cut) for a unit that is itself too large. Greedy combination keeps each segment
// as full as the next unit allows. Lines sit between paragraphs and sentences so
// an over-limit paragraph is first broken on its own single newlines — preserving
// that structure — before falling back to sentence and word boundaries.
func autoSplit(body string, limit int) []piece {
	whole := piece{text: body, end: len(body), raw: true}.trim()
	if whole.text == "" {
		return nil
	}
	if limit <= 0 || VisibleLen(whole.text) <= limit {
		return []piece{whole}
	}
	return packUnits(splitParagraphs(whole), limit, "\n\n", func(para piece) []piece {
		return packUnits(splitLines(para), limit, "\n", func(line piece) []piece {
			return packUnits(splitSentences(line), limit, " ", func(sentence piece) []piece {
				return packUnits(splitWords(sentence), limit, " ", func(word piece) []piece {
					return hardCut(word, limit)
				})
			})
		})
	})
}

// packUnits greedily joins units (with joiner) into <=limit-rune chunks. A unit
// that does not fit the current chunk flushes it; a unit that alone exceeds limit
// is broken down by overflow, whose leading pieces are flushed and whose last
// piece stays open so the following unit can pack onto it.
func packUnits(units []piece, limit int, joiner string, overflow func(piece) []piece) []piece {
	// Flattening never lengthens text (every rule drops or swaps characters
	// one for one), so a chunk whose raw rune count fits needs no flattening to
	// know it fits; only chunks near the limit pay for VisibleLen.
	fits := func(s string) bool {
		return utf8.RuneCountInString(s) <= limit || VisibleLen(s) <= limit
	}
	var out []piece
	var cur piece
	flush := func() {
		if cur.text != "" {
			out = append(out, cur)
			cur = piece{}
		}
	}
	for _, u := range units {
		if u = u.trim(); u.text == "" {
			continue
		}
		candidate := u
		if cur.text != "" {
			candidate = piece{text: cur.text + joiner + u.text, start: cur.start, end: u.end}
		}
		if fits(candidate.text) {
			cur = candidate
			continue
		}
		flush()
		if fits(u.text) {
			cur = u
			continue
		}
		pieces := overflow(u)
		for i, p := range pieces {
			if i == len(pieces)-1 {
				cur = p
			} else {
				out = append(out, p)
			}
		}
	}
	flush()
	return out
}

// splitLines breaks a paragraph into its individual lines (single-newline
// separated) — the boundary between paragraph and sentence granularity, so an
// over-limit paragraph keeps its line structure where the lines still fit.
func splitLines(p piece) []piece {
	var out []piece
	start := 0
	for i := range len(p.text) {
		if p.text[i] == '\n' {
			out = append(out, p.sub(start, i))
			start = i + 1
		}
	}
	return append(out, p.sub(start, len(p.text)))
}

// splitParagraphs groups the body into paragraphs separated by blank (whitespace-
// only) lines, preserving single newlines inside a paragraph.
func splitParagraphs(p piece) []piece {
	var paras []piece
	first, last := -1, -1
	for _, ln := range splitLines(p) {
		if strings.TrimSpace(ln.text) == "" {
			if first >= 0 {
				paras = append(paras, p.sub(first, last))
				first = -1
			}
			continue
		}
		if first < 0 {
			first = ln.start - p.start
		}
		last = ln.end - p.start
	}
	if first >= 0 {
		paras = append(paras, p.sub(first, last))
	}
	return paras
}

// splitSentences breaks text after a run of terminators (. ! ?) that is followed
// by whitespace or end-of-text, keeping the terminator with its sentence.
func splitSentences(p piece) []piece {
	text := p.text
	var out []piece
	keep := func(from, to int) {
		if s := p.sub(from, to).trim(); s.text != "" {
			out = append(out, s)
		}
	}
	start := 0
	for i := 0; i < len(text); i++ {
		// Terminators are ASCII, so a byte match never lands inside a multi-byte rune.
		if !isTerminator(text[i]) {
			continue
		}
		j := i
		for j+1 < len(text) && isTerminator(text[j+1]) {
			j++
		}
		next, _ := utf8.DecodeRuneInString(text[j+1:])
		if j+1 >= len(text) || unicode.IsSpace(next) {
			keep(start, j+1)
			start = j + 1
		}
		i = j
	}
	if start < len(text) {
		keep(start, len(text))
	}
	return out
}

func isTerminator(b byte) bool { return b == '.' || b == '!' || b == '?' }

// splitWords splits on any run of whitespace.
func splitWords(p piece) []piece {
	var out []piece
	start := -1
	for i, r := range p.text {
		switch {
		case unicode.IsSpace(r) && start >= 0:
			out = append(out, p.sub(start, i))
			start = -1
		case !unicode.IsSpace(r) && start < 0:
			start = i
		}
	}
	if start >= 0 {
		out = append(out, p.sub(start, len(p.text)))
	}
	return out
}

// hardCut slices a single over-limit word (one with no internal boundary, e.g. a
// very long URL) into limit-rune pieces — the last resort so no segment can ever
// exceed the platform ceiling. The word is flattened first: slicing raw Markdown
// (e.g. **abcdef**) mid-marker would leave unmatched delimiters (**abc, def**)
// that publish literally, since each piece becomes its own thread message.
// thread_segments is derived data, so flattening here is fine — posts.content
// keeps the authored Markdown.
//
// Each piece's range is its share of the raw word: exact when flattening changed
// nothing, proportional otherwise. Flattening never lengthens text, so the shares
// are never empty and never overlap.
func hardCut(word piece, limit int) []piece {
	flat := []rune(FlattenSocialText(word.text))
	total := len(flat)
	rawRunes := utf8.RuneCountInString(word.text)
	// rawByte returns the byte offset of the word's n-th rune, resuming the walk
	// where the previous call stopped.
	walked, walkedBytes := 0, 0
	rawByte := func(n int) int {
		for ; walked < n; walked++ {
			_, size := utf8.DecodeRuneInString(word.text[walkedBytes:])
			walkedBytes += size
		}
		return walkedBytes
	}
	var out []piece
	from := 0
	for cut := 0; cut < total; cut += limit {
		next := min(cut+limit, total)
		to := rawByte(next * rawRunes / total)
		out = append(out, piece{text: string(flat[cut:next]), start: word.start + from, end: word.start + to})
		from = to
	}
	return out
}
