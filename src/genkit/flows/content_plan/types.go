package content_plan

import (
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ContentPlanRequest is the input to the generateContentPlan flow.
type ContentPlanRequest struct {
	CampaignID string `json:"campaignId"`
	// AssetIDs limits the plan's sources to these of the campaign's assets;
	// empty uses all of them.
	AssetIDs []string `json:"assetIds,omitempty"`
	// LanguageOverride is a catalog code the request asked for explicitly;
	// empty writes in the campaign's language.
	LanguageOverride string `json:"languageOverride,omitempty"`
}

// GeneratePostsRequest is the input to the targeted generation entry point:
// generate exactly Count draft posts for a platform subset, in a
// single phase, with publish dates within [WindowStart, WindowEnd]. All fields
// are concrete — the assistant tool resolves any natural language before
// calling, so the engine stays deterministic.
type GeneratePostsRequest struct {
	CampaignID  string   `json:"campaignId"`
	PlatformIDs []string `json:"platformIds"` // subset of the campaign's target platforms
	PhaseID     string   `json:"phaseId"`     // a single campaign phase id
	Count       int      `json:"count"`       // number of posts to generate
	WindowStart string   `json:"windowStart"` // ISO YYYY-MM-DD (inclusive)
	WindowEnd   string   `json:"windowEnd"`   // ISO YYYY-MM-DD (inclusive)
	PostType    string   `json:"postType"`    // optional post-type slug; empty = platform default(s)
	// AssetIDs limits the sources to these of the campaign's assets ("use
	// only these"); empty uses all of them.
	AssetIDs []string `json:"assetIds,omitempty"`
	// LanguageOverride is a catalog code the request asked for explicitly;
	// empty writes in the campaign's language.
	LanguageOverride string `json:"languageOverride,omitempty"`
}

// DraftPost is both the AI output schema (via GenerateData[[]DraftPost]) and
// the shape persisted as an idea (origin content_plan) with its plan.
type DraftPost struct {
	Title       string   `json:"title"                   jsonschema:"description=Short descriptive title for the post"`
	Body        string   `json:"body"                    jsonschema:"description=A concise bullet-point thesis: 5-7 short key-point lines to expand later, NOT finished copy (max 500 chars). Stored as a draft_thesis note, not the post body."`
	ContentType string   `json:"contentType"             jsonschema:"description=Content format slug e.g. text-post article carousel thread video reel"`
	PlatformID  string   `json:"platformId"              jsonschema:"description=Exact platform ID string from the campaign e.g. linkedin x-twitter instagram"`
	PublishDate string   `json:"publishDate"             jsonschema:"description=ISO 8601 date YYYY-MM-DD within the campaign date range"`
	ToneNotes   string   `json:"toneNotes"               jsonschema:"description=How the campaign tone guidelines apply to this specific post"`
	PhaseID     string   `json:"phaseId"                 jsonschema:"description=Exact phase ID from the campaign phases list; every post must be assigned to one phase"`
	AssetRefs   []string `json:"assetRefs,omitempty"     jsonschema:"description=IDs of assets whose facts or ideas were directly used in this post; omit if none"`
	// SeriesID is the series a reserved slot was written for, set
	// server-side from the slot; nil for the plan's other ideas.
	SeriesID *string `json:"seriesId,omitempty"`
	// BrandVoiceID is the resolved brand voice for this post, set
	// server-side after generation. json:"-" keeps it out of the model schema.
	BrandVoiceID *string `json:"-"`
	// Saved is the idea the item was saved as, as saved, before anyone could
	// change it; nil until it is. json:"-" keeps it out of the model schema;
	// the stream's idea event carries its id.
	Saved *models.Idea `json:"-"`
}

// ContentPlanResponse is returned by the handler and the flow.
type ContentPlanResponse struct {
	CampaignID  string    `json:"campaignId"`
	GeneratedAt time.Time `json:"generatedAt"`
	// Ideas are what the plan proposes, saved as ideas (origin
	// content_plan) carrying their plan.
	Ideas    []DraftPost `json:"ideas"`
	Warnings []string    `json:"warnings,omitempty"`
	// Language is the code the plan was written in: the request's override,
	// else the campaign's.
	Language string `json:"language,omitempty"`
	// UsedAssets lists the campaign assets retrieved into the generation context
	// and offered to the model for this plan. Each post records only
	// the subset it actually drew on (Post.UsedAssetIDs), so this plan-level list
	// is a superset of any single post's binding. Empty when UseAssets is off or
	// nothing was retrieved.
	UsedAssets []AssetRef `json:"usedAssets,omitempty"`
}

// AssetRef is the id+title provenance of an asset that informed generation.
type AssetRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// resolvedPiece is an internal type used to build the prompt context.
type resolvedPiece struct {
	ID      string
	Title   string
	Excerpt string
}

// resolvedPlatform is an internal type used to build the prompt context.
type resolvedPlatform struct {
	ID           string
	Name         string
	PostTypes    string   // comma-separated slugs shown in the prompt
	AllowedSlugs []string // non-empty = hard-enforce these slugs in validateOutput; nil = allow all
	Cadence      string   // e.g. "1–2 posts per week"
	Constraints  string   // character limits, format notes
}

// resolvedPhase is an internal type used to build the prompt context.
type resolvedPhase struct {
	ID       string
	Name     string
	Purpose  string
	Sequence int
	// Window pins the phase's date window from the campaign's manual phase plan;
	// nil = derive it from the campaign dates.
	Window *dateWindow
}

// contentPlanTemplateData is the data passed to the user-prompt template.
//
// Batch is non-nil when the user template is rendered for a specific batch
// (the production path under parallel batching). The template uses Batch to
// emit the per-batch slot table — required count, phase mix, platform mix,
// date window — so the model produces exactly the slice we asked for. When
// Batch is nil, the template falls back to the global EstimatedPostCount
// rendering for a single-shot run.
type contentPlanTemplateData struct {
	Name                    string
	Description             string
	CampaignTypeLabel       string
	CampaignTypeDescription string
	Phases                  []resolvedPhase
	TargetPersona           string
	KeyMessages             string
	ToneGuidelines          string
	// BrandBlock is the resolved brand voice/audience/guardrails prompt block;
	// supersedes TargetPersona/ToneGuidelines in the template.
	BrandBlock string
	Language   string
	// LanguageRule is the shared instruction on which language to write in.
	LanguageRule string
	StartDate    string
	EndDate      string
	DayCount     int
	// OpenEnded is set when the campaign has no end date, so StartDate and
	// EndDate are only the stretch this run plans.
	OpenEnded          bool
	EstimatedPostCount int
	Platforms          []resolvedPlatform
	Assets             []resolvedPiece
	Batch              *batchSpec
	// PublishingDays is the comma-separated label list of enabled weekdays
	// (e.g. "Mon, Wed, Fri"), or "" when every day is enabled. The
	// server snaps any stray date to an enabled day regardless; this just
	// steers the model up front.
	PublishingDays string
}

// ValidationError is returned by the flow when preconditions are not met.
// Handlers map this to HTTP 400. Code, when set, names the precondition for
// a client to word its own way.
type ValidationError struct {
	Msg  string
	Code string
}

func (e *ValidationError) Error() string { return e.Msg }

// Reason is the error's Code.
func (e *ValidationError) Reason() string { return e.Code }

// CodeEndDateRequired is a campaign with no end date whose type has more
// than one phase: its phases need an end date to be laid out.
const CodeEndDateRequired = "end_date_required"

// AIError is returned when the Anthropic API call fails.
// Handlers map this to HTTP 502.
type AIError struct{ Msg string }

func (e *AIError) Error() string { return e.Msg }

// ── SSE types ─────────────────────────────────────────────────────────────────

// SSEEventKind identifies the three SSE event types emitted by GenerateDraft.
type SSEEventKind string

const (
	SSEEventStep     SSEEventKind = "step"
	SSEEventIdea     SSEEventKind = "idea"
	SSEEventWarning  SSEEventKind = "warning"
	SSEEventComplete SSEEventKind = "complete"
	SSEEventError    SSEEventKind = "error"
)

// StepEventPayload is the data payload for a "step" SSE event.
type StepEventPayload struct {
	Step   string `json:"step"`
	Status string `json:"status"` // always "done"
}

// IdeaEventPayload is the data payload for an "idea" SSE event.
// Emitted incrementally during model generation for each planned idea
// as it is parsed from the streaming model response.
//
// Index is the post's deterministic global slot index assigned by the batch
// planner — stable across runs and independent of arrival order. Under
// parallel batching, posts arrive interleaved by completion time, so the
// stream-arrival order is not a reliable identifier; the UI should place
// posts by Index, not by the order they appear on the wire.
//
// ID is the saved idea's id. Every idea is inserted before its event
// fires, so the client can reference it (triage, compile, draft)
// immediately rather than waiting for the "complete" event.
type IdeaEventPayload struct {
	Idea  DraftPost `json:"idea"`
	Index int       `json:"index"`
	ID    string    `json:"id"`
}

// WarningPayload is the data payload for a "warning" SSE event.
// Emitted when a parsed post is dropped (validation failure) or
// rejected (persist failure). Index points at the global slot the
// post would have occupied; clients can use it to remove a previously
// emitted preview if the post was streamed before being rejected.
type WarningPayload struct {
	Message string `json:"message"`
	Index   int    `json:"index,omitzero"`
}

// ErrorEventPayload is the data payload for an "error" SSE event.
type ErrorEventPayload struct {
	Message string `json:"message"`
	Code    int    `json:"code"` // HTTP semantic: 400, 502, 500
}

// OnEventFunc is an optional callback invoked after each flow step completes.
// name is one of the SSEEventKind constants; data is JSON-serialisable.
// A nil OnEventFunc is valid — the flow runs silently.
type OnEventFunc func(name SSEEventKind, data any)
