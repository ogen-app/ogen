package platforms

import (
	"net/url"
	"strings"
	"unicode"
)

// TagLink adds utm_source=source, utm_medium=social and
// utm_campaign=<campaign as a slug> to link. A parameter the link already has
// is kept as it is, and a link that doesn't parse is returned unchanged. The
// query is re-encoded, so parameter order may change.
func TagLink(link, source, campaign string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return link
	}
	q := u.Query()
	set := func(k, v string) {
		if v != "" && !q.Has(k) {
			q.Set(k, v)
		}
	}
	set("utm_source", source)
	set("utm_medium", "social")
	set("utm_campaign", CampaignSlug(campaign))
	u.RawQuery = q.Encode()
	return u.String()
}

// CampaignSlug turns a campaign name into a lower-case, dash-separated token
// for a utm_campaign value: "Spring Recipes 2027!" → "spring-recipes-2027".
func CampaignSlug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	return b.String()
}
