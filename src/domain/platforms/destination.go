package platforms

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Rules for networks that publish the title and take the destination link in
// a field of their own (Pinterest).
const (
	RuleRequiresTitle = "requires_title" // The network publishes the title, so it can't be empty
	RuleLinkNotHTTPS  = "link_not_https" // The destination link must be https://
	RuleLinkShortened = "link_shortened" // A URL shortener, which the network may treat as spam
)

// shortenerHosts are URL shorteners a destination link must not use.
var shortenerHosts = []string{
	"bit.ly", "t.co", "tinyurl.com", "ow.ly", "buff.ly", "is.gd", "rebrand.ly", "lnkd.in",
	"goo.gl", "t.ly", "cutt.ly", "shorturl.at", "rb.gy", "tiny.cc", "bl.ink", "s.id", "v.gd",
}

// IsShortenedLink reports whether link points at a known URL shortener.
func IsShortenedLink(link string) bool {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil {
		return false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	return slices.Contains(shortenerHosts, host)
}

// checkPublishedTitle requires a title on a network that publishes it.
func checkPublishedTitle(post *models.Post, p *models.Platform, _ PostTypeRule, _ []models.PostAttachment) []ValidationError {
	if !p.TextConstraints.RequiresTitle || strings.TrimSpace(post.Title) != "" {
		return nil
	}
	return []ValidationError{{
		Platform: p.ID,
		Rule:     RuleRequiresTitle,
		Expected: "non-empty title",
		Actual:   "empty",
		Message:  fmt.Sprintf("%s publishes the title, so a post needs one", p.Name),
	}}
}

// checkDestinationLink checks a link the network takes in its own field: a
// valid https:// address that isn't a URL shortener. No link is fine.
func checkDestinationLink(post *models.Post, p *models.Platform, _ PostTypeRule, _ []models.PostAttachment) []ValidationError {
	link := strings.TrimSpace(post.CTAUrl)
	if !p.TextConstraints.DestinationLink || link == "" {
		return nil
	}
	if e := DestinationLinkError(link); e != nil {
		e.Platform = p.ID
		if e.Rule == RuleLinkNotHTTPS {
			e.Message = fmt.Sprintf("%s only takes https:// links", p.Name)
		}
		return []ValidationError{*e}
	}
	return nil
}

// DestinationLinkError checks a link a network takes in its own field: a
// valid https:// address that isn't a URL shortener. nil when it passes; the
// error's Platform is for the caller to set.
func DestinationLinkError(link string) *ValidationError {
	link = strings.TrimSpace(link)
	fail := func(rule, expected, msg string) *ValidationError {
		return &ValidationError{Rule: rule, Expected: expected, Actual: link, Message: msg}
	}
	if err := ValidateLink(link); err != nil {
		return fail(RuleInvalidLink, "an absolute https URL", fmt.Sprintf("link is not a valid web address: %v", err))
	}
	if !strings.HasPrefix(strings.ToLower(link), "https://") {
		return fail(RuleLinkNotHTTPS, "an https:// link", "destination links must start with https://")
	}
	if IsShortenedLink(link) {
		return fail(RuleLinkShortened, "the full address", "short links can be treated as spam; use the full address")
	}
	return nil
}
