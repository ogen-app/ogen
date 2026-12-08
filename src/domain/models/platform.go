package models

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"
)

// ImageConstraints is the structured rule set carried per platform row
// for post-attachment validation. It serialises as JSON in a
// jsonb column.
//
// Storing this on the platform row (rather than a Go-side map keyed by
// some platform identifier) keeps the rules portable across
// installations and sets up the spec's §6 "per-workspace override"
// hint cleanly — overrides land as a separate table joined onto
// platforms, no validator change needed.
type ImageConstraints struct {
	MaxFileSizeBytes      int64    `json:"max_file_size_bytes"`
	AllowedFormats        []string `json:"allowed_formats"`
	AnimatedGIFSupported  bool     `json:"animated_gif_supported"`
	MaxAttachmentsPerPost int      `json:"max_attachments_per_post"`
	// MaxAltTextChars caps an image's alt text in characters (runes). 0 means
	// the platform takes no alt text, so the publisher doesn't send it.
	MaxAltTextChars int `json:"max_alt_text_chars"`
}

func (c ImageConstraints) Value() (driver.Value, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func (c *ImageConstraints) Scan(src any) error {
	switch v := src.(type) {
	case string:
		if v == "" {
			*c = ImageConstraints{}
			return nil
		}
		return json.Unmarshal([]byte(v), c)
	case []byte:
		if len(v) == 0 {
			*c = ImageConstraints{}
			return nil
		}
		return json.Unmarshal(v, c)
	case nil:
		*c = ImageConstraints{}
		return nil
	default:
		return fmt.Errorf("ImageConstraints: cannot scan %T", src)
	}
}

// IsZero reports whether c carries no rules — used by callers to skip
// validation cleanly when a platform has not opted in to constraints.
func (c ImageConstraints) IsZero() bool {
	return !c.HasFileRules() && c.MaxAltTextChars == 0
}

// HasFileRules reports whether c carries any rule about the image file itself
// (size, format, animation, count) — as opposed to only an alt-text cap, which
// must not switch the file checks on against zero-valued rules.
func (c ImageConstraints) HasFileRules() bool {
	return c.MaxFileSizeBytes != 0 ||
		len(c.AllowedFormats) != 0 ||
		c.AnimatedGIFSupported ||
		c.MaxAttachmentsPerPost != 0
}

// PDFConstraints is the sibling rule set for PDF post attachments.
// A zero value means "this platform does not accept PDFs",
// which the validator surfaces as a soft warning.
type PDFConstraints struct {
	MaxFileSizeBytes      int64    `json:"max_file_size_bytes"`
	AllowedFormats        []string `json:"allowed_formats"`
	MaxPages              int      `json:"max_pages"`
	MaxAttachmentsPerPost int      `json:"max_attachments_per_post"`
}

func (c PDFConstraints) Value() (driver.Value, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func (c *PDFConstraints) Scan(src any) error {
	switch v := src.(type) {
	case string:
		if v == "" {
			*c = PDFConstraints{}
			return nil
		}
		return json.Unmarshal([]byte(v), c)
	case []byte:
		if len(v) == 0 {
			*c = PDFConstraints{}
			return nil
		}
		return json.Unmarshal(v, c)
	case nil:
		*c = PDFConstraints{}
		return nil
	default:
		return fmt.Errorf("PDFConstraints: cannot scan %T", src)
	}
}

func (c PDFConstraints) IsZero() bool {
	return c.MaxFileSizeBytes == 0 &&
		len(c.AllowedFormats) == 0 &&
		c.MaxPages == 0 &&
		c.MaxAttachmentsPerPost == 0
}

// VideoConstraints is the sibling rule set for video post attachments.
// A zero value means "this platform does not accept video",
// which the validator surfaces as a soft warning — mirroring the PDF
// branch. Duration/resolution/aspect fields are only enforced when
// non-zero, so a platform can opt into just the checks it cares about.
type VideoConstraints struct {
	MaxFileSizeBytes      int64    `json:"max_file_size_bytes"`
	AllowedFormats        []string `json:"allowed_formats"` // e.g. ["mp4","mov","webm"]
	MaxDurationSeconds    int      `json:"max_duration_seconds"`
	MinDurationSeconds    int      `json:"min_duration_seconds"` // Reels/Shorts have floors
	MaxWidth              int      `json:"max_width"`            // 0 = unbounded
	MaxHeight             int      `json:"max_height"`           // 0 = unbounded
	AllowedAspectRatios   []string `json:"allowed_aspect_ratios"`
	MaxAttachmentsPerPost int      `json:"max_attachments_per_post"` // usually 1
	// RequiresVideoTitle blocks publishing a video post whose title is empty.
	// A product rule for YouTube, where an untitled upload would be titled from
	// the description's first line or "Untitled Video"; feed/Reel platforms
	// have no separate title, so this stays false for them.
	RequiresVideoTitle bool `json:"requires_video_title"`
}

func (c VideoConstraints) Value() (driver.Value, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func (c *VideoConstraints) Scan(src any) error {
	switch v := src.(type) {
	case string:
		if v == "" {
			*c = VideoConstraints{}
			return nil
		}
		return json.Unmarshal([]byte(v), c)
	case []byte:
		if len(v) == 0 {
			*c = VideoConstraints{}
			return nil
		}
		return json.Unmarshal(v, c)
	case nil:
		*c = VideoConstraints{}
		return nil
	default:
		return fmt.Errorf("VideoConstraints: cannot scan %T", src)
	}
}

func (c VideoConstraints) IsZero() bool {
	return c.MaxFileSizeBytes == 0 &&
		len(c.AllowedFormats) == 0 &&
		c.MaxDurationSeconds == 0 &&
		c.MinDurationSeconds == 0 &&
		c.MaxWidth == 0 &&
		c.MaxHeight == 0 &&
		len(c.AllowedAspectRatios) == 0 &&
		c.MaxAttachmentsPerPost == 0 &&
		!c.RequiresVideoTitle
}

// TextConstraints is the sibling rule set for post text length.
// The opaque `constraints` prose column still feeds the model prompt; this
// carries the machine-readable limits the composer's Validations panel (and
// the publish gate) check against.
//
// Char limits vary by platform AND by post type — LinkedIn feed posts cap at
// 3000 while native articles allow ~100k — so the default lives here with
// PerPostType overriding it per slug. Counts are Unicode code points
// (runes), not bytes. A zero value means "no text limit on this platform".
type TextConstraints struct {
	// MaxContentChars is the default body-text ceiling applied to every post
	// type that PerPostType doesn't override. 0 = unbounded.
	MaxContentChars int `json:"max_content_chars"`
	// MaxTitleChars caps the title on platforms with a distinct title field
	// (YouTube, LinkedIn article). 0 = no separate title limit.
	MaxTitleChars int `json:"max_title_chars"`
	// PerPostType overrides MaxContentChars for specific post-type slugs —
	// e.g. LinkedIn {"article": 100000} while its feed posts stay at 3000.
	PerPostType map[string]int `json:"per_post_type,omitempty"`
	// MaxFirstCommentChars caps a post's first comment. 0 = the platform
	// takes no first comment.
	MaxFirstCommentChars int `json:"max_first_comment_chars,omitzero"`
	// FirstCommentPerPostType overrides MaxFirstCommentChars per slug; 0
	// turns the first comment off for that type (e.g. stories).
	FirstCommentPerPostType map[string]int `json:"first_comment_per_post_type,omitempty"`
	// RequiresTitle: the network publishes the title (Pinterest's pin title)
	// and a post can't go out without one.
	RequiresTitle bool `json:"requires_title,omitzero"`
	// DestinationLink: the network takes the post's link (cta_url) in a field
	// of its own, so it is sent there instead of appended to the text.
	DestinationLink bool `json:"destination_link,omitzero"`
}

func (c TextConstraints) Value() (driver.Value, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

func (c *TextConstraints) Scan(src any) error {
	switch v := src.(type) {
	case string:
		if v == "" {
			*c = TextConstraints{}
			return nil
		}
		// Reset first: json.Unmarshal merges into an existing PerPostType map
		// (and leaves omitted scalars untouched), so a reused receiver would
		// otherwise carry state from a prior scan.
		*c = TextConstraints{}
		return json.Unmarshal([]byte(v), c)
	case []byte:
		if len(v) == 0 {
			*c = TextConstraints{}
			return nil
		}
		*c = TextConstraints{}
		return json.Unmarshal(v, c)
	case nil:
		*c = TextConstraints{}
		return nil
	default:
		return fmt.Errorf("TextConstraints: cannot scan %T", src)
	}
}

func (c TextConstraints) IsZero() bool {
	return c.MaxContentChars == 0 &&
		c.MaxTitleChars == 0 &&
		len(c.PerPostType) == 0 &&
		c.MaxFirstCommentChars == 0 &&
		len(c.FirstCommentPerPostType) == 0
}

// FirstCommentLimitFor returns the first-comment ceiling for a post-type
// slug: the FirstCommentPerPostType override when present, otherwise
// MaxFirstCommentChars. Zero means the type takes no first comment.
func (c TextConstraints) FirstCommentLimitFor(slug string) int {
	if v, ok := c.FirstCommentPerPostType[slug]; ok {
		return v
	}
	return c.MaxFirstCommentChars
}

// WithFirstCommentOf returns c carrying the first-comment limits of from.
func (c TextConstraints) WithFirstCommentOf(from TextConstraints) TextConstraints {
	c.MaxFirstCommentChars = from.MaxFirstCommentChars
	c.FirstCommentPerPostType = from.FirstCommentPerPostType
	return c
}

// WithPublishRulesOf returns c carrying the title and destination-link rules
// of from, which operators don't edit.
func (c TextConstraints) WithPublishRulesOf(from TextConstraints) TextConstraints {
	c.RequiresTitle = from.RequiresTitle
	c.DestinationLink = from.DestinationLink
	return c
}

// ContentLimitFor returns the resolved body-text ceiling for a post-type
// slug: the PerPostType override when present, otherwise MaxContentChars.
// A zero return means "unbounded" — callers skip the check.
func (c TextConstraints) ContentLimitFor(slug string) int {
	if v, ok := c.PerPostType[slug]; ok {
		return v
	}
	return c.MaxContentChars
}

// Canvas is a recommended pixel size for a post type's artwork.
type Canvas struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// PostTypeCanvases maps a post-type slug to its recommended canvas — e.g.
// Instagram {"story": 1080×1920}. Only media-bearing types carry one; a slug
// that is absent has no recommendation.
type PostTypeCanvases map[string]Canvas

func (m PostTypeCanvases) Value() (driver.Value, error) {
	if m == nil {
		return "{}", nil
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func (m *PostTypeCanvases) Scan(src any) error {
	// Start from an empty map: json.Unmarshal merges into an existing one, so a
	// reused receiver would otherwise keep slugs from a prior scan.
	*m = PostTypeCanvases{}
	switch v := src.(type) {
	case string:
		if v == "" {
			return nil
		}
		return json.Unmarshal([]byte(v), m)
	case []byte:
		if len(v) == 0 {
			return nil
		}
		return json.Unmarshal(v, m)
	case nil:
		return nil
	default:
		return fmt.Errorf("PostTypeCanvases: cannot scan %T", src)
	}
}

// Connect modes of a platform.
const (
	ConnectModeOAuth       = "oauth"
	ConnectModeTelegramBot = "telegram_bot"
)

// VisibleToGroups reports whether an enabled platform is available to a
// workspace in the given tenant groups.
func (p *Platform) VisibleToGroups(groupIDs []string) bool {
	if !p.Enabled {
		return false
	}
	if len(p.AllowedGroupIDs) == 0 {
		return true
	}
	for _, id := range groupIDs {
		if slices.Contains(p.AllowedGroupIDs, id) {
			return true
		}
	}
	return false
}

type Platform struct {
	bun.BaseModel `bun:"table:platforms,alias:pl" swaggerignore:"true"`

	ID   string `bun:"id,pk"        json:"id"`
	Name string `bun:"name,notnull" json:"name"`
	// ZernioID is the Zernio wire slug ("twitter", "linkedin", …). It replaces
	// the retired Go registry's sqidToZernioID map: the publish path
	// and connect flow resolve this off the row. "" means the operator has not
	// yet assigned a slug (the row is not publishable until they do).
	ZernioID string `bun:"zernio_id,notnull,default:''" json:"zernio_id"`
	// Enabled is the operator soft on/off switch. A disabled platform
	// drops from GET /api/platforms and blocks new connects, but already-scheduled
	// posts still publish (the publish path resolves zernio_id regardless).
	Enabled bool `bun:"enabled,notnull,default:false" json:"enabled"`
	// ConnectSupported records whether Ogen can OAuth-redirect connect this
	// platform. false documents the Bluesky-style app-password exclusion as data
	// rather than code.
	ConnectSupported bool        `bun:"connect_supported,notnull,default:true" json:"connect_supported"`
	PostTypes        PostTypeMap `bun:"post_types,notnull,type:jsonb"          json:"post_types"`
	// SupportedPostTypes is the Zernio-publishable subset of PostTypes' slugs
	// — replaces SupportedPlatform.SupportedPostTypes. PostTypes carries
	// every slug for display; this array marks which ones actually publish.
	SupportedPostTypes StringSlice      `bun:"supported_post_types,notnull,type:jsonb"      json:"supported_post_types"`
	Cadence            string           `bun:"cadence,notnull"                              json:"cadence"`
	Constraints        string           `bun:"constraints,notnull"                          json:"constraints"`
	ImageConstraints   ImageConstraints `bun:"image_constraints,notnull,type:jsonb"         json:"image_constraints"`
	PDFConstraints     PDFConstraints   `bun:"pdf_constraints,notnull,type:jsonb"           json:"pdf_constraints"`
	VideoConstraints   VideoConstraints `bun:"video_constraints,notnull,type:jsonb"         json:"video_constraints"`
	TextConstraints    TextConstraints  `bun:"text_constraints,notnull,type:jsonb"          json:"text_constraints"`
	// PostTypeCanvases is the recommended artwork size per media-bearing
	// post-type slug, surfaced on the post-type rules (composer hints, the
	// Figma plugin's board frames).
	PostTypeCanvases PostTypeCanvases `bun:"post_type_canvases,notnull,type:jsonb" json:"post_type_canvases"`
	// ConnectMode is how a workspace connects an account: ConnectModeOAuth
	// (Zernio's sign-in redirect) or ConnectModeTelegramBot (Zernio's bot made
	// an admin of a chat). No bun default: an INSERT must write it as given.
	ConnectMode string `bun:"connect_mode,notnull" json:"connect_mode"`
	// AnalyticsSupported is false for networks that share no post or
	// follower stats; Ogen then never asks Zernio for them.
	AnalyticsSupported bool `bun:"analytics_supported,notnull" json:"analytics_supported"`
	// LiveEditSupported marks networks whose published posts can still be
	// edited from Ogen.
	LiveEditSupported bool `bun:"live_edit_supported,notnull" json:"live_edit_supported"`
	// AllowedGroupIDs limits an enabled platform to workspaces in at least one
	// of these tenant groups. Empty means every workspace. Operator-only, so it
	// stays off the tenant JSON.
	AllowedGroupIDs StringSlice `bun:"allowed_group_ids,notnull,type:jsonb" json:"-"`
	// SortOrder drives composer/picker ordering.
	SortOrder int       `bun:"sort_order,notnull,default:0"                 json:"sort_order"`
	CreatedAt time.Time `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt time.Time `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}
