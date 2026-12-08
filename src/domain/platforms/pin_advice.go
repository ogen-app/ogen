package platforms

import (
	"fmt"
	"math"
	"net/url"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Advice codes: things worth fixing on a pin that never block publishing.
const (
	AdviceImageNot2x3     = "image_not_2_3"
	AdviceLinkMissing     = "link_missing"
	AdviceAltTextMissing  = "alt_text_missing"
	AdviceLinkRepeated    = "link_repeated"
	pinRatio              = 2.0 / 3.0
	pinRatioTolerance     = 0.02
	RepeatedLinkWindowDay = 2
)

// Advice is a non-blocking suggestion for a post. AttachmentID names the
// attachment it is about, when it is about one.
type Advice struct {
	Code         string `json:"code"`
	Message      string `json:"message"`
	AttachmentID string `json:"attachment_id,omitempty"`
	// Count is how many other posts share the link, for link_repeated.
	Count int `json:"count,omitempty"`
}

// PinAdvice is the advice for a Pinterest pin: an image that isn't 2:3 (it
// gets a smaller tile), no destination link, an image without alt text, and
// repeated other posts linking to the same page within RepeatedLinkWindowDay
// days.
func PinAdvice(post *models.Post, atts []models.PostAttachment, repeated int) []Advice {
	var out []Advice
	for _, a := range atts {
		if !strings.HasPrefix(a.MimeType, "image/") {
			continue
		}
		if a.Width > 0 && a.Height > 0 && math.Abs(float64(a.Width)/float64(a.Height)-pinRatio) > pinRatioTolerance {
			out = append(out, Advice{
				Code:         AdviceImageNot2x3,
				Message:      fmt.Sprintf("The image is %d × %d. Square or wide images get a smaller pin; crop it to 2:3.", a.Width, a.Height),
				AttachmentID: a.ID,
			})
		}
		if strings.TrimSpace(a.AltText) == "" {
			out = append(out, Advice{Code: AdviceAltTextMissing, Message: "Describe the image for people using a screen reader.", AttachmentID: a.ID})
		}
	}
	if strings.TrimSpace(post.CTAUrl) == "" {
		out = append(out, Advice{Code: AdviceLinkMissing, Message: "No link: people can save this pin but can't visit your site."})
	}
	if repeated > 0 {
		out = append(out, Advice{
			Code:    AdviceLinkRepeated,
			Message: fmt.Sprintf("%d other pins link to this page within %d days. Space them out.", repeated, RepeatedLinkWindowDay),
			Count:   repeated,
		})
	}
	return out
}

// NormalizeLink is the form two links are compared in: lower-case host
// without www., no utm_* parameters, no fragment and no trailing slash.
func NormalizeLink(link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(link)
	}
	q := u.Query()
	for k := range q {
		if strings.HasPrefix(strings.ToLower(k), "utm_") {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	u.Fragment = ""
	u.Host = strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	u.Scheme = strings.ToLower(u.Scheme)
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawPath = ""
	return u.String()
}
