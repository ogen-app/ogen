package marketing

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/sanity"
)

// ErrNoRelease is a release number with no published release.
var ErrNoRelease = errors.New("marketing: no such published release")

// releaseListSize is how many releases ListReleases offers.
const releaseListSize = 20

// ReleaseOption is a published release a broadcast can start from, and the
// newest broadcast already built from it.
type ReleaseOption struct {
	sanity.ReleaseSummary
	BroadcastID string
}

// ListReleases returns the published releases, newest first.
func (s *Broadcasts) ListReleases(ctx context.Context) ([]ReleaseOption, error) {
	if s.d.Releases == nil {
		return nil, nil
	}
	list, err := s.d.Releases.Releases(ctx, releaseListSize)
	if err != nil {
		return nil, err
	}
	numbers := make([]int, 0, len(list))
	for _, r := range list {
		numbers = append(numbers, r.Number)
	}
	used, err := s.d.Repo.ForReleases(ctx, numbers)
	if err != nil {
		return nil, err
	}
	out := make([]ReleaseOption, 0, len(list))
	for _, r := range list {
		out = append(out, ReleaseOption{ReleaseSummary: r, BroadcastID: used[r.Number]})
	}
	return out, nil
}

// CreateFromRelease builds a draft from a published release, sent as topic
// (product_updates when empty) to audienceID.
func (s *Broadcasts) CreateFromRelease(ctx context.Context, number int, audienceID, topic, actor string) (*models.EmailBroadcast, error) {
	if s.d.Releases == nil {
		return nil, ErrNoRelease
	}
	r, err := s.d.Releases.Release(ctx, number)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, ErrNoRelease
	}
	content, err := json.Marshal(ReleaseDocument(r))
	if err != nil {
		return nil, err
	}
	title := fmt.Sprintf("Ogen %d: %s", r.Number, r.Title)
	return s.Create(ctx, BroadcastInput{
		Name: title, Label: "Changelog", Subject: title, PreviewText: r.Summary,
		Topic: cmp.Or(topic, models.TopicProductUpdates), AudienceID: audienceID, ContentJSON: string(content),
		ReleaseNumber: r.Number,
	}, actor)
}

// availabilityLabels name a highlight's availability on its release item.
var availabilityLabels = map[string]string{"everyone": "New", "rolling-out": "Rolling out", "beta": "Beta"}

// ReleaseDocument turns a release into a broadcast's blocks: a heading, the
// summary, the cover, one release item per highlight, the fixes and a
// button to the release page. Pictures keep their Sanity CDN address.
func ReleaseDocument(r *sanity.Release) broadcast.Document {
	page := r.PageURL()
	id := func(part string, i int) string {
		return "release-" + strconv.Itoa(r.Number) + "-" + part + "-" + strconv.Itoa(i)
	}
	doc := broadcast.Document{
		textBlock(id("heading", 0), "heading", map[string]any{"level": 1}, fmt.Sprintf("Ogen %d: %s", r.Number, r.Title)),
		textBlock(id("summary", 0), "paragraph", map[string]any{}, r.Summary),
	}
	if r.Cover.URL != "" {
		doc = append(doc, broadcast.Block{ID: id("cover", 0), Type: "image", Props: map[string]any{
			"url": sanityImage(r.Cover.URL), "alt": r.Cover.Alt, "href": page, "width": "full",
		}})
	}
	for i, h := range r.Highlights {
		props := map[string]any{
			"label": cmp.Or(availabilityLabels[h.Availability], "New"), "title": h.Title,
			"text": firstParagraph(h.Text), "href": page, "linkLabel": "Read more",
		}
		if h.Media.URL != "" {
			props["imageUrl"], props["imageAlt"] = sanityImage(h.Media.URL), h.Media.Alt
		}
		doc = append(doc, broadcast.Block{ID: id("highlight", i), Type: "releaseItem", Props: props})
	}
	if len(r.Fixes) > 0 {
		doc = append(doc, textBlock(id("fixes", 0), "heading", map[string]any{"level": 2}, "Fixes and improvements"))
		for i, f := range r.Fixes {
			doc = append(doc, textBlock(id("fix", i), "bulletListItem", map[string]any{}, f))
		}
	}
	return append(doc, broadcast.Block{ID: id("button", 0), Type: "button", Props: map[string]any{
		"label": "Read the release", "href": page, "variant": "filled", "align": "center",
	}})
}

func textBlock(id, typ string, props map[string]any, text string) broadcast.Block {
	content, _ := json.Marshal([]broadcast.Inline{{Type: "text", Text: text, Styles: map[string]any{}}})
	return broadcast.Block{ID: id, Type: typ, Props: props, Content: content}
}

// firstParagraph is a highlight's opening paragraph: a release item is a
// summary, and the release page has the rest.
func firstParagraph(s string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(s), "\n\n")
	return strings.TrimSpace(first)
}

// sanityImage asks Sanity's CDN for the picture at the 2× column width, in
// its own format: a WebP an email client can't show is never asked for.
func sanityImage(u string) string {
	if strings.Contains(u, "?") {
		return u
	}
	return u + "?w=1200&fit=max"
}
