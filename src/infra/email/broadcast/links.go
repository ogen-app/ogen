package broadcast

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Link is one link an email carries, as sent (with its UTM tags), and the
// words and block that show it, for the report.
type Link struct {
	URL   string
	Label string
}

// track tags href for the campaign and records it with label.
func (r *renderer) track(href, label string) string {
	out := r.withUTM(href)
	r.links = append(r.links, Link{URL: out, Label: label})
	return out
}

// withUTM adds the broadcast's UTM tags to an http(s) link that carries none
// of its own.
func (r *renderer) withUTM(href string) string {
	href = strings.TrimSpace(href)
	u, err := url.Parse(href)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return href
	}
	for k := range u.Query() {
		if strings.HasPrefix(strings.ToLower(k), "utm_") {
			return href
		}
	}
	tags := url.Values{"utm_source": {"email"}, "utm_medium": {"broadcast"}}
	if r.opts.Campaign != "" {
		tags.Set("utm_campaign", r.opts.Campaign)
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += tags.Encode()
	return u.String()
}

// Slug makes a UTM campaign of a broadcast's name: lower case letters and
// digits, words joined by "-", at most 60 characters.
func Slug(name string) string {
	var sb strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if dash && sb.Len() > 0 {
				sb.WriteByte('-')
			}
			sb.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	s := sb.String()
	if len(s) > 60 {
		s = s[:60]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s = strings.TrimRight(s, "-")
	}
	return s
}

// joinLabel is a link's words and the title of the block it is in.
func joinLabel(words, title string) string {
	words, title = strings.TrimSpace(words), strings.TrimSpace(title)
	switch {
	case title == "":
		return words
	case words == "":
		return title
	}
	return words + " · " + title
}
