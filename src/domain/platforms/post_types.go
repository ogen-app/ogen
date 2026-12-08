package platforms

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

// PostTypeRule captures the structural requirements for one post-type
// slug. Slugs are stable across platforms (the seed at
// `database/migrations/20240107000002_seed_platforms.up.sql` reuses the
// same identifiers everywhere), so the table is keyed by slug rather
// than by (platform, slug).
//
// `MaxAttachments == -1` means "unbounded by this rule" — the
// per-platform attachment validator still applies its own cap from
// ImageConstraints.MaxAttachmentsPerPost. `AllowedKinds == nil` means
// the rule does not restrict attachment kinds (only counts).
// `RequiresLink` makes the post's CTAUrl mandatory and well-formed.
type PostTypeRule struct {
	RequiresContent bool
	RequiresLink    bool
	AllowedKinds    []string
	MinAttachments  int
	MaxAttachments  int
}

// postTypeRules holds the v1 rule table. A slug present in
// `Platform.PostTypes` but absent from this map is whitelist-only:
// validation passes, and the platform handles the rest server-side.
var postTypeRules = map[string]PostTypeRule{
	"text-post": {MinAttachments: 0, MaxAttachments: 0},

	// The network builds the card from the target page's Open Graph tags, and
	// an attached image would replace the card rather than add to it. The
	// message is optional: Facebook's feed API takes a link or a message.
	models.PostTypeLinkPost: {RequiresLink: true, MinAttachments: 0, MaxAttachments: 0},

	"image-post": {AllowedKinds: []string{KindImage}, MinAttachments: 1, MaxAttachments: -1},
	"carousel":   {AllowedKinds: []string{KindImage}, MinAttachments: 2, MaxAttachments: -1},
	// Telegram's media group: photos and videos mixed in one message.
	"album": {AllowedKinds: []string{KindImage, KindVideo}, MinAttachments: 2, MaxAttachments: 10},

	"video": {AllowedKinds: []string{KindVideo}, MinAttachments: 1, MaxAttachments: 1},
	"reel":  {AllowedKinds: []string{KindVideo}, MinAttachments: 1, MaxAttachments: 1},
	"short": {AllowedKinds: []string{KindVideo}, MinAttachments: 1, MaxAttachments: 1},

	"poll":   {RequiresContent: true, MinAttachments: 0, MaxAttachments: 0},
	"thread": {RequiresContent: true, MinAttachments: 0, MaxAttachments: -1},

	"article":        {RequiresContent: true, MinAttachments: 0, MaxAttachments: -1},
	"long-form-post": {RequiresContent: true, MinAttachments: 0, MaxAttachments: -1},
	"newsletter":     {RequiresContent: true, MinAttachments: 0, MaxAttachments: -1},

	"story": {AllowedKinds: []string{KindImage, KindVideo}, MinAttachments: 1, MaxAttachments: 1},
}

// RuleFor returns the structural rule for a post-type slug. The second
// return is false for whitelist-only slugs (live-video, event, etc.).
func RuleFor(slug string) (PostTypeRule, bool) {
	r, ok := postTypeRules[slug]
	return r, ok
}

// ValidatePostType enforces the whitelist plus per-type structural
// rules used by the Draft → ReadyForPublish gate. A nil
// platform, or an empty post type, short-circuits to nil; callers
// rely on the upstream required-field check to surface those.
func ValidatePostType(post *models.Post, p *models.Platform, atts []models.PostAttachment) []ValidationError {
	if p == nil || post == nil || post.PlatformPostType == "" {
		return nil
	}

	if _, ok := p.PostTypes[post.PlatformPostType]; !ok {
		return []ValidationError{{
			Platform: p.ID,
			Rule:     RulePostTypeUnknown,
			Expected: strings.Join(sortedSlugs(p.PostTypes), ","),
			Actual:   post.PlatformPostType,
			Message:  fmt.Sprintf("post type %q is not supported on %s", post.PlatformPostType, p.Name),
		}}
	}

	// A thread's structure lives in ThreadSegments and the attachments'
	// segment_index, which the single-message checks can't express, so it
	// is validated per segment instead.
	if post.PlatformPostType == models.PostTypeThread {
		return validateThread(post, p, atts)
	}

	// Runs for whitelist-only types too: any single post loses its dividers.
	errs := checkThreadBreaks(post, p)
	rule, ok := postTypeRules[post.PlatformPostType]
	if !ok {
		return errs
	}
	for _, check := range postTypeChecks {
		errs = append(errs, check(post, p, rule, atts)...)
	}
	return errs
}

// postTypeCheck validates one constraint family of a single-message post.
type postTypeCheck func(post *models.Post, p *models.Platform, rule PostTypeRule, atts []models.PostAttachment) []ValidationError

// postTypeChecks run in order; their errors are concatenated.
var postTypeChecks = []postTypeCheck{
	checkRequiresContent,
	checkPublishedTitle,
	checkLink,
	checkDestinationLink,
	checkAttachmentCount,
	checkAttachmentKinds,
	checkVideoTitle,
	checkCharLimits,
}

// checkThreadBreaks rejects divider lines in a single post on a platform that
// takes threads. The author meant them as breaks between posts, but a single
// post publishes flattened, which drops them, so the breaks would vanish. It
// matches the lines SplitThread splits on, so the two never disagree.
func checkThreadBreaks(post *models.Post, p *models.Platform) []ValidationError {
	if _, ok := p.PostTypes[models.PostTypeThread]; !ok || !HasThreadBreaks(post.Content) {
		return nil
	}
	return []ValidationError{{
		Platform: p.ID,
		Rule:     RuleThreadBreaksInSinglePost,
		Expected: "no divider lines, or post type \"thread\"",
		Actual:   "divider lines in a " + post.PlatformPostType,
		Message:  "This has breaks between posts but isn't a thread. Make it a thread, or remove the breaks.",
	}}
}

// checkRequiresContent measures the flattened body: content that is only
// Markdown syntax (e.g. a lone "---") publishes as empty.
func checkRequiresContent(post *models.Post, p *models.Platform, rule PostTypeRule, _ []models.PostAttachment) []ValidationError {
	if !rule.RequiresContent || strings.TrimSpace(FlattenSocialText(post.Content)) != "" {
		return nil
	}
	return []ValidationError{{
		Platform: p.ID,
		Rule:     RuleRequiresContent,
		Expected: "non-empty content",
		Actual:   "empty",
		Message:  fmt.Sprintf("post type %q requires non-empty content", post.PlatformPostType),
	}}
}

// checkLink requires a well-formed link on post types that publish one.
func checkLink(post *models.Post, p *models.Platform, rule PostTypeRule, _ []models.PostAttachment) []ValidationError {
	if !rule.RequiresLink {
		return nil
	}
	link := strings.TrimSpace(post.CTAUrl)
	if link == "" {
		return []ValidationError{{
			Platform: p.ID,
			Rule:     RuleRequiresLink,
			Expected: "a link",
			Actual:   "empty",
			Message:  fmt.Sprintf("post type %q requires a link", post.PlatformPostType),
		}}
	}
	if err := ValidateLink(link); err != nil {
		return []ValidationError{{
			Platform: p.ID,
			Rule:     RuleInvalidLink,
			Expected: "an absolute http(s) URL",
			Actual:   link,
			Message:  fmt.Sprintf("link is not a valid web address: %v", err),
		}}
	}
	return nil
}

func checkAttachmentCount(post *models.Post, p *models.Platform, rule PostTypeRule, atts []models.PostAttachment) []ValidationError {
	var errs []ValidationError
	if len(atts) < rule.MinAttachments {
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleMinAttachments,
			Expected: fmt.Sprintf(">= %d", rule.MinAttachments),
			Actual:   strconv.Itoa(len(atts)),
			Message:  fmt.Sprintf("post type %q requires at least %d attachment(s); got %d", post.PlatformPostType, rule.MinAttachments, len(atts)),
		})
	}
	if rule.MaxAttachments != -1 && len(atts) > rule.MaxAttachments {
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleMaxAttachments,
			Expected: fmt.Sprintf("<= %d", rule.MaxAttachments),
			Actual:   strconv.Itoa(len(atts)),
			Message:  fmt.Sprintf("post type %q allows at most %d attachment(s); got %d", post.PlatformPostType, rule.MaxAttachments, len(atts)),
		})
	}
	return errs
}

func checkAttachmentKinds(post *models.Post, p *models.Platform, rule PostTypeRule, atts []models.PostAttachment) []ValidationError {
	if len(rule.AllowedKinds) == 0 {
		return nil
	}
	var errs []ValidationError
	for i := range atts {
		kind := AttachmentKind(atts[i].MimeType)
		if slices.Contains(rule.AllowedKinds, kind) {
			continue
		}
		errs = append(errs, ValidationError{
			Platform:     p.ID,
			AttachmentID: atts[i].ID,
			Rule:         RuleAttachmentKind,
			Expected:     strings.Join(rule.AllowedKinds, ","),
			Actual:       kind,
			Message:      fmt.Sprintf("post type %q does not allow %s attachments", post.PlatformPostType, kindLabel(kind)),
		})
	}
	return errs
}

// checkVideoTitle requires a title for video post types on platforms that
// can't publish untitled video (YouTube).
func checkVideoTitle(post *models.Post, p *models.Platform, rule PostTypeRule, _ []models.PostAttachment) []ValidationError {
	if !slices.Contains(rule.AllowedKinds, KindVideo) || !p.VideoConstraints.RequiresVideoTitle || strings.TrimSpace(post.Title) != "" {
		return nil
	}
	return []ValidationError{{
		Platform: p.ID,
		Rule:     RuleRequiresVideoTitle,
		Expected: "non-empty title",
		Actual:   "empty",
		Message:  fmt.Sprintf("%s requires a title for %s posts", p.Name, post.PlatformPostType),
	}}
}

// checkCharLimits enforces the same char limits the composer shows, so a
// client bug can't slip an over-length post past the publish gate. Content
// is counted by VisibleLen (the flattened text that publishes, not the
// Markdown syntax); a zero limit is unbounded.
// contentLen counts the post's text the way its platform does: Telegram
// counts the text left once its HTML is parsed (a link counts its text, not
// its URL); every other network gets the flattened text plus any appended link.
func contentLen(post *models.Post, p *models.Platform) int {
	if p.ZernioID == ZernioTelegram {
		return TelegramVisibleLen(post.Content)
	}
	return OutboundLen(post)
}

func checkCharLimits(post *models.Post, p *models.Platform, _ PostTypeRule, _ []models.PostAttachment) []ValidationError {
	var errs []ValidationError
	if limit := p.TextConstraints.ContentLimitFor(post.PlatformPostType); limit > 0 {
		if n := contentLen(post, p); n > limit {
			errs = append(errs, ValidationError{
				Platform: p.ID,
				Rule:     RuleMaxContentChars,
				Expected: fmt.Sprintf("<= %d characters", limit),
				Actual:   strconv.Itoa(n),
				Message:  fmt.Sprintf("%s post allows up to %d characters; content is %d", p.Name, limit, n),
			})
		}
	}
	if limit := p.TextConstraints.MaxTitleChars; limit > 0 {
		if n := utf8.RuneCountInString(post.Title); n > limit {
			errs = append(errs, ValidationError{
				Platform: p.ID,
				Rule:     RuleMaxTitleChars,
				Expected: fmt.Sprintf("<= %d characters", limit),
				Actual:   strconv.Itoa(n),
				Message:  fmt.Sprintf("%s title allows up to %d characters; title is %d", p.Name, limit, n),
			})
		}
	}
	return errs
}

// MaxThreadSegments is the built-in default cap on how many messages one thread
// post may carry. CON-292 made it operator-controllable via
// platform_global_limits — validateThread reads the live GlobalLimits() value;
// this const is the fallback default, mirrored by
// models.DefaultPlatformGlobalLimits().MaxThreadSegments and the migration seed.
const MaxThreadSegments = 25

// validateThread runs the CON-284 per-segment publish rules for a thread post,
// replacing the whole-post content/attachment checks that can't express a
// thread's structure:
//   - segment count is 2..MaxThreadSegments (a single message is an ordinary post);
//   - each segment carries non-empty content within the platform's per-segment
//     char limit (X 280 / Threads 500 — "thread" has no per-type override, so the
//     platform default applies);
//   - each attachment's segment_index (optional as of R2: NULL ⇒ root) is in
//     range, and the media within each segment obeys the platform's kind/count rules.
func validateThread(post *models.Post, p *models.Platform, atts []models.PostAttachment) []ValidationError {
	var errs []ValidationError
	segs := post.ThreadSegments
	n := len(segs)
	// Operator-controlled ceiling; defaults to MaxThreadSegments.
	maxSeg := GlobalLimits().MaxThreadSegments

	switch {
	case n < 2:
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleThreadSegmentCount,
			Expected: ">= 2 messages",
			Actual:   strconv.Itoa(n),
			Message:  "a thread needs at least 2 messages",
		})
	case n > maxSeg:
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleThreadSegmentCount,
			Expected: fmt.Sprintf("<= %d messages", maxSeg),
			Actual:   strconv.Itoa(n),
			Message:  fmt.Sprintf("a thread allows at most %d messages; got %d", maxSeg, n),
		})
	}

	limit := p.TextConstraints.ContentLimitFor(post.PlatformPostType)
	for i := range segs {
		seg := i
		if strings.TrimSpace(segs[i].Content) == "" {
			errs = append(errs, ValidationError{
				Platform: p.ID,
				Rule:     RuleRequiresContent,
				Expected: "non-empty content",
				Actual:   "empty",
				Message:  fmt.Sprintf("thread message %d is empty", i+1),
				Segment:  &seg,
			})
			continue
		}
		if limit > 0 {
			// Count what publishes, not the Markdown syntax around it: the
			// per-message ceiling governs the flattened caption, and
			// this must match the composer's counter, which reads the preview
			// endpoint's char_count — both go through VisibleLen.
			if c := VisibleLen(segs[i].Content); c > limit {
				errs = append(errs, ValidationError{
					Platform: p.ID,
					Rule:     RuleMaxContentChars,
					Expected: fmt.Sprintf("<= %d characters", limit),
					Actual:   strconv.Itoa(c),
					Message:  fmt.Sprintf("thread message %d allows up to %d characters; content is %d", i+1, limit, c),
					Segment:  &seg,
				})
			}
		}
	}

	errs = append(errs, validateThreadAttachments(p, atts, n)...)
	return errs
}

// validateThreadAttachments range-checks each attachment's segment_index (NULL ⇒
// root, segment 0, as of R2), then runs the platform's media rules within each
// segment (reusing ValidatePostAttachments scoped to the segment's media). Iterates
// segments in order so the returned errors are stable.
func validateThreadAttachments(p *models.Platform, atts []models.PostAttachment, segCount int) []ValidationError {
	var errs []ValidationError
	bySegment := map[int][]models.PostAttachment{}
	for i := range atts {
		att := atts[i]
		// segment_index is optional. The delimited-body authoring flow
		// does not pin media per segment, so a NULL index means "attach to the root
		// message" (segment 0) — the whole-post default. An explicit index is still
		// range-checked (the advanced per-segment pinning path sets it).
		idx := 0
		if att.SegmentIndex != nil {
			idx = *att.SegmentIndex
		}
		if idx < 0 || idx >= segCount {
			seg := idx
			errs = append(errs, ValidationError{
				Platform:     p.ID,
				AttachmentID: att.ID,
				Rule:         RuleThreadSegmentIndex,
				Expected:     fmt.Sprintf("segment_index in [0, %d]", max(segCount-1, 0)),
				Actual:       strconv.Itoa(idx),
				Message:      fmt.Sprintf("attachment segment_index %d is out of range for a %d-message thread", idx, segCount),
				Segment:      &seg,
			})
			continue
		}
		bySegment[idx] = append(bySegment[idx], att)
	}
	for idx := range segCount {
		segAtts := bySegment[idx]
		if len(segAtts) == 0 {
			continue
		}
		seg := idx
		for _, e := range ValidatePostAttachments(segAtts, p) {
			e.Segment = &seg
			errs = append(errs, e)
		}
	}
	return errs
}

// ValidatePublishReadiness is the single publish-gate entry point shared by the
// REST create/update paths, the schedule service, and the assistant's readiness
// advisor. For an ordinary post it runs the whole-post media rules
// (ValidateForPublish) plus the per-post-type rules (ValidatePostType); for a
// thread post it runs ONLY the per-segment gate, because the
// whole-post media caps would wrongly count every segment's media against one
// per-post limit. Both kinds then run the first-comment rules. Returns the
// per-platform error map (keyed by platform.ID);
// empty when the post passes or platform is nil.
func ValidatePublishReadiness(post *models.Post, platform *models.Platform, atts []models.PostAttachment) map[string][]ValidationError {
	if platform == nil {
		return map[string][]ValidationError{}
	}
	out := map[string][]ValidationError{}
	if post == nil || !post.IsThread() {
		out = ValidateForPublish(atts, []*models.Platform{platform})
	}
	if typeErrs := ValidatePostType(post, platform, atts); len(typeErrs) > 0 {
		out[platform.ID] = append(out[platform.ID], typeErrs...)
	}
	if fcErrs := checkFirstComment(post, platform); len(fcErrs) > 0 {
		out[platform.ID] = append(out[platform.ID], fcErrs...)
	}
	return out
}

// checkFirstComment rejects a first comment the platform or post type can't
// take, one over the platform's comment limit, and a delay off the menu. The
// comment is counted like the body: as the flattened text that publishes.
func checkFirstComment(post *models.Post, p *models.Platform) []ValidationError {
	if post == nil || !post.HasFirstComment() {
		return nil
	}
	limit := p.TextConstraints.FirstCommentLimitFor(post.PlatformPostType)
	if limit <= 0 {
		return []ValidationError{{
			Platform: p.ID,
			Rule:     RuleFirstCommentUnsupported,
			Expected: "no first comment",
			Actual:   "first comment set",
			Message:  fmt.Sprintf("%s %s posts can't take a first comment", p.Name, post.PlatformPostType),
		}}
	}
	var errs []ValidationError
	if n := VisibleLen(post.FirstComment); n > limit {
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleMaxFirstCommentChars,
			Expected: fmt.Sprintf("<= %d characters", limit),
			Actual:   strconv.Itoa(n),
			Message:  fmt.Sprintf("%s first comment allows up to %d characters; comment is %d", p.Name, limit, n),
		})
	}
	if !models.ValidFirstCommentDelay(post.FirstCommentDelayMinutes) {
		errs = append(errs, ValidationError{
			Platform: p.ID,
			Rule:     RuleFirstCommentDelay,
			Expected: "one of 0, 1, 3, 5, 10 minutes",
			Actual:   strconv.Itoa(post.FirstCommentDelayMinutes),
			Message:  "first comment delay must be 0, 1, 3, 5 or 10 minutes",
		})
	}
	return errs
}

func sortedSlugs(m models.PostTypeMap) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ResolvedPostTypeRule is the JSON-friendly projection of a
// PostTypeRule with platform-specific caps already applied. A nil
// MaxAttachments means "unbounded by this rule" — the UI should treat
// it as no upper limit. AllowedKinds is always a non-nil slice so
// clients can iterate without a nil check.
type ResolvedPostTypeRule struct {
	RequiresContent bool `json:"requires_content"`
	// RequiresLink marks a post type that publishes a target URL (cta_url)
	// the network unfurls into a preview card; the publish gate rejects an
	// empty or malformed one.
	RequiresLink   bool     `json:"requires_link"`
	AllowedKinds   []string `json:"allowed_kinds"`
	MinAttachments int      `json:"min_attachments"`
	MaxAttachments *int     `json:"max_attachments"`
	// MaxContentChars is the body-text ceiling for this post type, resolved
	// from the platform's TextConstraints (per-post-type override, else the
	// platform default). nil means unbounded — the UI shows no counter cap.
	// Counts are Unicode code points, matching the server-side check.
	MaxContentChars *int `json:"max_content_chars"`
	// Segmented marks a post type whose composer authors an ordered list of
	// messages rather than one body (the "thread" type). MaxContentChars
	// then carries the PER-SEGMENT limit (X 280 / Threads 500), and the UI renders
	// the segmented composer with a counter per message. false for every other type.
	Segmented bool `json:"segmented"`
	// MaxSegments caps how many messages a segmented type may carry
	// (GlobalLimits().MaxThreadSegments, set in Harbor). nil when the type is
	// not segmented.
	MaxSegments *int `json:"max_segments" extensions:"x-nullable"`
}

// PostTypeRuleView is one entry in the platform-scoped rules response.
// Rule is nil for whitelist-only slugs (e.g. live-video, event) — the
// platform accepts them but Ogen enforces no structural rules.
// Canvas is the recommended artwork size; nil for text-only types and for
// slugs the catalog has no size for.
type PostTypeRuleView struct {
	Slug          string                `json:"slug"`
	Label         string                `json:"label"`
	WhitelistOnly bool                  `json:"whitelist_only"`
	Rule          *ResolvedPostTypeRule `json:"rule"`
	Canvas        *models.Canvas        `json:"canvas"`
	// MaxFirstCommentChars caps the post type's first comment; 0 means the
	// type takes none and the composer hides the field.
	MaxFirstCommentChars int `json:"max_first_comment_chars"`
}

// ResolvePostTypeRules returns the per-slug rules for a platform with
// MaxAttachments sentinels resolved against the platform's
// ImageConstraints / PDFConstraints caps. The slice is sorted by slug
// for stable client rendering.
func ResolvePostTypeRules(p *models.Platform) []PostTypeRuleView {
	if p == nil {
		return []PostTypeRuleView{}
	}
	slugs := sortedSlugs(p.PostTypes)
	out := make([]PostTypeRuleView, 0, len(slugs))
	for _, slug := range slugs {
		view := PostTypeRuleView{
			Slug:                 slug,
			Label:                p.PostTypes[slug],
			MaxFirstCommentChars: p.TextConstraints.FirstCommentLimitFor(slug),
		}
		rule, ok := postTypeRules[slug]
		if !ok {
			view.WhitelistOnly = true
			out = append(out, view)
			continue
		}
		view.Rule = &ResolvedPostTypeRule{
			RequiresContent: rule.RequiresContent,
			RequiresLink:    rule.RequiresLink,
			AllowedKinds:    ensureKinds(rule.AllowedKinds),
			MinAttachments:  rule.MinAttachments,
			MaxAttachments:  resolveMaxAttachments(rule, p),
			MaxContentChars: resolveMaxContentChars(slug, p),
			Segmented:       slug == models.PostTypeThread,
		}
		if view.Rule.Segmented {
			view.Rule.MaxSegments = new(GlobalLimits().MaxThreadSegments)
		}
		view.Canvas = resolveCanvas(slug, rule, p)
		out = append(out, view)
	}
	return out
}

func ensureKinds(k []string) []string {
	if k == nil {
		return []string{}
	}
	return append([]string(nil), k...)
}

func resolveMaxAttachments(r PostTypeRule, p *models.Platform) *int {
	if r.MaxAttachments != -1 {
		v := r.MaxAttachments
		return &v
	}
	if slices.Contains(r.AllowedKinds, KindImage) && p.ImageConstraints.MaxAttachmentsPerPost > 0 {
		v := p.ImageConstraints.MaxAttachmentsPerPost
		return &v
	}
	if slices.Contains(r.AllowedKinds, KindPDF) && p.PDFConstraints.MaxAttachmentsPerPost > 0 {
		v := p.PDFConstraints.MaxAttachmentsPerPost
		return &v
	}
	return nil
}

// resolveMaxContentChars projects the platform's text limit for one slug
// into the nil-means-unbounded pointer shape the client expects.
func resolveMaxContentChars(slug string, p *models.Platform) *int {
	if limit := p.TextConstraints.ContentLimitFor(slug); limit > 0 {
		return &limit
	}
	return nil
}

// MaxCanvasSide caps a canvas's width and height, in pixels.
const MaxCanvasSide = 8192

// TakesArtwork reports whether slug's publish rule allows an image or a
// video, which makes it a post type a canvas can be set for. A slug with no
// rule takes none.
func TakesArtwork(slug string) bool {
	rule, ok := postTypeRules[slug]
	return ok && takesArtwork(rule)
}

func takesArtwork(rule PostTypeRule) bool {
	return slices.Contains(rule.AllowedKinds, KindImage) || slices.Contains(rule.AllowedKinds, KindVideo)
}

// resolveCanvas returns the platform's recommended canvas for slug, or nil
// when the type takes no artwork or the catalog has no size for it.
func resolveCanvas(slug string, rule PostTypeRule, p *models.Platform) *models.Canvas {
	if !takesArtwork(rule) {
		return nil
	}
	c, ok := p.PostTypeCanvases[slug]
	if !ok || c.Width <= 0 || c.Height <= 0 {
		return nil
	}
	return &c
}

func kindLabel(kind string) string {
	if kind == "" {
		return "unknown"
	}
	return kind
}
