package platforms

import (
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TelegramHTML turns the editor's Markdown into the HTML Telegram's Bot API
// parses (parse_mode HTML), which is what Zernio sends Telegram posts as:
//
//	**bold** → <b>   *italic* → <i>   ~~strike~~ → <s>   `code` → <code>
//	``` block ``` → <pre>   [text](url) → <a href>   > quote → <blockquote>
//	||spoiler|| → <tg-spoiler>
//
// Telegram has no headings or lists, so a heading becomes a bold line and list
// items start with "• " or "N. "; a *** divider is dropped (no threads). Plain
// text is escaped, because Telegram rejects the whole post on a stray <, > or &
// ("Can't parse entities").
func TelegramHTML(markdown string) string {
	if strings.TrimSpace(markdown) == "" {
		return ""
	}
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	var (
		out   []string
		fence codeFence
		pre   []string
		quote []string
	)
	flushQuote := func() {
		if len(quote) > 0 {
			out = append(out, "<blockquote>"+strings.Join(quote, "\n")+"</blockquote>")
			quote = nil
		}
	}
	for _, line := range lines {
		delimiter, code := fence.next(line)
		if delimiter {
			if pre != nil {
				out = append(out, "<pre>"+strings.Join(pre, "\n")+"</pre>")
				pre = nil
			} else {
				flushQuote()
				pre = []string{}
			}
			continue
		}
		if code {
			pre = append(pre, html.EscapeString(line))
			continue
		}
		if isRuleLine(strings.TrimSpace(line)) {
			flushQuote()
			continue
		}
		if m := reBlockquote.FindString(line); m != "" {
			quote = append(quote, telegramInline(line[len(m):]))
			continue
		}
		flushQuote()
		out = append(out, telegramBlockLine(line))
	}
	if pre != nil { // an unclosed fence runs to the end of the body
		out = append(out, "<pre>"+strings.Join(pre, "\n")+"</pre>")
	}
	flushQuote()

	text := strings.Join(out, "\n")
	if strings.Contains(text, "\n\n\n") {
		text = reBlankRuns.ReplaceAllString(text, "\n\n")
	}
	return strings.TrimSpace(text)
}

// telegramBlockLine renders one line outside code and quotes: a heading as a
// bold line, list markers as plain bullets and numbers.
func telegramBlockLine(line string) string {
	if !mayHaveBlockMarker(line) {
		return telegramInline(line)
	}
	if m := reHeading.FindString(line); m != "" {
		if body := strings.TrimSpace(line[len(m):]); body != "" {
			return "<b>" + telegramInline(body) + "</b>"
		}
		return ""
	}
	if m := reBullet.FindStringSubmatch(line); m != nil {
		return m[1] + "• " + telegramInline(line[len(m[0]):])
	}
	if m := reOrdered.FindStringSubmatch(line); m != nil {
		return m[1] + m[2] + ". " + telegramInline(line[len(m[0]):])
	}
	return telegramInline(line)
}

var (
	reSpoiler   = regexp.MustCompile(`\|\|([^|\s](?:[^|]*[^|\s])?)\|\|`)
	reAutolinkE = regexp.MustCompile(`&lt;((?:https?|mailto):.+?)&gt;`)
	reHeld      = regexp.MustCompile("\x01(\\d+)\x01")
)

// placeholderBytes are the bytes telegramInline uses to hold markup aside
// while the emphasis rules run; they are removed from the input first, so
// text can't forge a placeholder.
const placeholderBytes = "\x00\x01"

// telegramInline renders a line's inline Markdown as Telegram HTML. Escapes,
// code spans and link targets are held aside first, so emphasis rules never
// touch code or a URL; a link's label is still formatted.
func telegramInline(input string) string {
	s := strings.Map(func(r rune) rune {
		if strings.ContainsRune(placeholderBytes, r) {
			return -1
		}
		return r
	}, input)
	s = reEscaped.ReplaceAllStringFunc(s, func(m string) string {
		return maskChar + strconv.Itoa(int(m[1])) + maskChar
	})
	var held []string
	hold := func(markup string) string {
		held = append(held, markup)
		return "\x01" + strconv.Itoa(len(held)-1) + "\x01"
	}
	s = reCode.ReplaceAllStringFunc(s, func(m string) string {
		return hold("<code>" + html.EscapeString(m[1:len(m)-1]) + "</code>")
	})
	s = html.EscapeString(s)

	s = reImage.ReplaceAllString(s, "$1")
	s = reLink.ReplaceAllStringFunc(s, func(m string) string {
		g := reLink.FindStringSubmatch(m)
		text, href := g[1], g[2]
		open := `<a href="` + strings.ReplaceAll(href, `"`, "&quot;") + `">`
		if text == "" {
			return hold(open + href + "</a>")
		}
		return hold(open) + text + "</a>"
	})
	s = reAutolinkE.ReplaceAllStringFunc(s, func(m string) string {
		url := reAutolinkE.FindStringSubmatch(m)[1]
		return hold(`<a href="` + url + `">` + url + "</a>")
	})

	s = reBoldItalicStar.ReplaceAllString(s, "<b><i>$1</i></b>")
	s = reBoldItalicUnder.ReplaceAllString(s, "<b><i>$1</i></b>")
	s = reBoldStar.ReplaceAllString(s, "<b>$1</b>")
	s = reBoldUnder.ReplaceAllString(s, "<b>$1</b>")
	s = wrapItalic(s, '*')
	s = wrapItalic(s, '_')
	s = reStrike.ReplaceAllString(s, "<s>$1</s>")
	s = reSpoiler.ReplaceAllString(s, "<tg-spoiler>$1</tg-spoiler>")

	s = reHeld.ReplaceAllStringFunc(s, func(m string) string {
		i, err := strconv.Atoi(m[1 : len(m)-1])
		if err != nil || i >= len(held) {
			return ""
		}
		return held[i]
	})
	return reMasked.ReplaceAllStringFunc(s, func(m string) string {
		code, _ := strconv.Atoi(m[len(maskChar) : len(m)-len(maskChar)])
		return html.EscapeString(string(rune(code)))
	})
}

// wrapItalic is stripItalic that keeps the emphasis as <i>.
func wrapItalic(s string, marker rune) string {
	runes := []rune(s)
	var b strings.Builder
	for i := 0; i < len(runes); {
		if runes[i] == marker && canOpenEmphasis(runes, i, marker) {
			if j := findCloseEmphasis(runes, i, marker); j > 0 {
				b.WriteString("<i>" + string(runes[i+1:j]) + "</i>")
				i = j + 1
				continue
			}
		}
		b.WriteRune(runes[i])
		i++
	}
	return b.String()
}

var reTag = regexp.MustCompile(`<[^>]*>`)

// TelegramVisibleLen counts the characters subscribers see once Telegram has
// parsed the post's HTML: tags drop out, entities count as one character and
// a link counts its text, not its URL. Telegram's 4096 / 1024 limits apply to
// this text.
func TelegramVisibleLen(markdown string) int {
	return utf8.RuneCountInString(html.UnescapeString(reTag.ReplaceAllString(TelegramHTML(markdown), "")))
}
