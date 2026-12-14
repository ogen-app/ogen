package campaign_assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ogen-app/ogen/src/domain/language"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/genkit"
	"github.com/pgvector/pgvector-go"
	"golang.org/x/sync/errgroup"

	"github.com/ogen-app/ogen/src/domain/campaignphase"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/viewcontext"
	"github.com/ogen-app/ogen/src/genkit/embedopts"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/consistency"
	"github.com/ogen-app/ogen/src/genkit/flows/content_plan"
	"github.com/ogen-app/ogen/src/genkit/flows/draft_post"
	"github.com/ogen-app/ogen/src/genkit/flows/enrich_brief"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/flowkit"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/assistantundo"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/calendarcheck"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/overview"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/reschedule"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/state"
	"github.com/ogen-app/ogen/src/usecase/campaigngoal"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/qualityauto"
	"github.com/ogen-app/ogen/src/usecase/scheduling"
)

// ── Context key for per-request state ────────────────────────────────────────

type ctxKey int

const requestStateKey ctxKey = iota

// requestState is the per-turn state the tools read and write. The runner sets
// it before generation and reads the *Result fields afterwards to finalise the
// response (mirrors post_assistant).
type requestState struct {
	campaignID string
	campaign   *models.Campaign
	repos      CampaignAssistantRepos
	onEvent    OnEventFunc
	// instruction is the current user turn, passed to draftPost as steering for
	// the Sonnet drafter.
	instruction string
	// embedder backs the askCampaignAssets read tool; nil / unavailable
	// degrades that tool to "search unavailable".
	embedder ai.Embedder

	// Injected sub-flow callbacks, invoked as tools.
	contentPlan func(ctx context.Context, req content_plan.ContentPlanRequest, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error)
	enrichBrief func(ctx context.Context, req enrich_brief.EnrichBriefRequest, onEvent enrich_brief.OnEventFunc) (*enrich_brief.EnrichBriefResponse, error)
	// overview backs the getCampaignOverview read tool.
	overview *overview.Service
	// generatePosts backs the generatePosts targeted-generation tool;
	// maxGeneratePosts caps a single call.
	generatePosts    func(ctx context.Context, req content_plan.GeneratePostsRequest, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error)
	maxGeneratePosts int
	// draftPost backs the draftPost tool: rewrite chat research into
	// extended, content-first post drafts; maxDraftPosts caps a single call.
	draftPost     func(ctx context.Context, req draft_post.DraftPostRequest, onEvent draft_post.OnEventFunc) (*draft_post.DraftPostResponse, error)
	deletePost    func(ctx context.Context, post *models.Post, actor string) (bool, error)
	cancelPost    func(ctx context.Context, postID, actor string) error
	maxDraftPosts int
	// qualityAuto queues the drafts draftPost writes for scoring.
	qualityAuto *qualityauto.Service
	// proposalThreshold is the largest generatePosts / draftPost batch run
	// without asking; 0 means the default.
	proposalThreshold int
	// checkBrief / checkPosts back the read-only consistency review tools.
	checkBrief func(ctx context.Context, campaignID string, onEvent consistency.OnEventFunc) (*consistency.BriefReview, error)
	checkPosts func(ctx context.Context, req consistency.PostsCheckRequest, onEvent consistency.OnEventFunc) (*consistency.PostsReview, error)

	// mu guards heavyReserved and writes. genkit dispatches a turn's tool calls in parallel
	// goroutines, so the one-heavy-action-per-turn latch must be a synchronised
	// reservation, not a read of the *Result fields below (which are written only
	// after a sub-flow completes — a TOCTOU race + data race). See
	// reserveHeavyAction.
	mu            sync.Mutex
	heavyReserved bool
	// ask is the last askCampaignAssets answer's sources, for the client's
	// card; guarded by mu.
	ask *AskResult
	// heavyUsed is set once a confirmed call holding the slot reached its
	// work, so the slot stays taken after the call returns.
	heavyUsed bool
	// writes lists the actions of committed write tools in commit order. The
	// cheap date tools skip the heavy reservation and may run in parallel, so
	// the order they finish in is only known here.
	writes []string
	// snapshot is the campaign's state at the start of the turn; the budget
	// guard reads its goal.
	snapshot state.Snapshot
	// hub and notifier announce committed work to the campaign's owner.
	hub      eventhub.Hub
	notifier *notify.Service

	// Results set by tools, read by the runner after generation. Only the tool
	// that won the heavy-action reservation writes a heavy result, so these need
	// no locking: distinct single-writer fields, read after the tool barrier.
	contentPlanResult    *ContentPlanResult
	briefResult          *BriefResult
	generatedPostsResult *GeneratedPostsResult
	draftPostResult      *DraftPostResult
	datesResult          *DatesResult
	platformsResult      *PlatformsResult
	goalResult           *GoalResult
	redistributeResult   *RedistributeResult
	// The reviews as the flow returned them, and as the tools returned
	// them: findings keyed and offered, the dismissed set aside.
	briefReviewResult *consistency.BriefReview
	postsReviewResult *consistency.PostsReview
	briefReviewOut    *ReviewOutput
	postsReviewOut    *ReviewOutput
}

// reserveHeavyAction atomically claims the single heavy-action slot for this
// turn. It returns true to the first caller and false to every caller after —
// so at most one expensive LLM sub-flow tool (content plan, targeted posts,
// brief enrich, or a consistency review) runs per chat turn. This is
// the precise cost guard CON-112 wanted — "don't chain several heavy Sonnet
// sub-flows in one turn" — decoupled from the tool-call turn budget so cheap
// read tools can still iterate. It must reserve up front, not check the *Result
// fields: genkit runs a turn's tool calls in parallel goroutines, so a
// completion-based check both races on those fields and lets two heavy tools
// dispatched together both start. Cheap DB-only tools (setCampaignDates,
// redistributePosts) never reserve and may run alongside.
func (st *requestState) reserveHeavyAction() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.heavyReserved {
		return false
	}
	st.heavyReserved = true
	return true
}

// heavyHeldKey marks a ctx whose confirmation already holds the turn's heavy
// slot for the tool it runs.
type heavyHeldKey struct{}

// reserveHeavy claims the heavy slot for a tool call, or finds it already
// held for this call by the offer being confirmed.
func (st *requestState) reserveHeavy(ctx context.Context) bool {
	if held, _ := ctx.Value(heavyHeldKey{}).(bool); held {
		st.mu.Lock()
		st.heavyUsed = true
		st.mu.Unlock()
		return true
	}
	return st.reserveHeavyAction()
}

// holdHeavySlot is a heavy tool's Prepare: confirming its offer claims the
// turn's heavy slot first, so an offer whose work couldn't start this turn
// stays open instead of being answered and skipped. The release gives the
// slot back unless the confirmed call reached its work: when the
// confirmation lost the race to answer the offer, or the call refused
// first, the turn's other work can still run.
func holdHeavySlot(ctx context.Context) (context.Context, func(), error) {
	st := getRequestState(ctx)
	if !st.reserveHeavyAction() {
		return nil, nil, assistantkit.Refused(heavyConfirmLater)
	}
	release := func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if !st.heavyUsed {
			st.heavyReserved = false
		}
	}
	return context.WithValue(ctx, heavyHeldKey{}, true), release, nil
}

// heavyConfirmLater is the refusal when an offer's work can't start because
// another heavy action already ran this turn.
const heavyConfirmLater = "Another campaign action already ran in this message, so that offer is still waiting. Confirm it again in your next message."

// heavySkipNote steers the planner to stop and reply after a heavy action has
// already run this turn, rather than chaining a second expensive sub-flow. It is
// surfaced to the model as an ordinary (non-error) tool result so the turn is
// never aborted — genkit treats a tool that returns a Go error as fatal.
// recordWrite notes that a write tool committed, in completion order.
func (st *requestState) recordWrite(action string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.writes = append(st.writes, action)
}

const heavySkipNote = "A campaign action already ran in this turn. Do not call any more action tools now — reply to the user with a short summary of what was done, and offer to do anything else in a follow-up message."

func withRequestState(ctx context.Context, s *requestState) context.Context {
	return context.WithValue(ctx, requestStateKey, s)
}

func getRequestState(ctx context.Context) *requestState {
	return ctx.Value(requestStateKey).(*requestState)
}

// sameCampaign refuses a call for another campaign than the turn's: an
// offer for one campaign confirmed in another's thread.
func (st *requestState) sameCampaign(id string) error {
	if id == "" || id == st.campaignID {
		return nil
	}
	return assistantkit.Refused("that offer is for another campaign; open that campaign to run it")
}

// newRequestState builds the state the tools of one turn share.
func newRequestState(cfg CampaignAssistantFlowConfig, repos CampaignAssistantRepos, campaign *models.Campaign, instruction string, onEvent OnEventFunc) *requestState {
	return &requestState{
		campaignID:        campaign.ID,
		campaign:          campaign,
		repos:             repos,
		onEvent:           onEvent,
		instruction:       instruction,
		embedder:          cfg.Embedder,
		contentPlan:       cfg.ContentPlan,
		enrichBrief:       cfg.EnrichBrief,
		overview:          cfg.Overview,
		generatePosts:     cfg.GeneratePosts,
		maxGeneratePosts:  cfg.MaxGeneratePosts,
		draftPost:         cfg.DraftPost,
		deletePost:        cfg.DeletePost,
		cancelPost:        cfg.CancelPost,
		maxDraftPosts:     cfg.MaxDraftPosts,
		proposalThreshold: cfg.ProposalThreshold,
		checkBrief:        cfg.CheckBrief,
		checkPosts:        cfg.CheckPosts,
		qualityAuto:       cfg.QualityAuto,
	}
}

// ── Tool input/output types ──────────────────────────────────────────────────

// EnrichBriefInput is the input for the enrichBrief tool.
type EnrichBriefInput struct {
	Instruction string `json:"instruction,omitempty" jsonschema:"description=Optional freeform steering for the brief (e.g. make it more B2B and technical). Omit to tighten the current brief as it stands."`
	// CampaignID names the campaign of an offer made on another screen.
	CampaignID string `json:"campaignId,omitempty" jsonschema:"description=Leave empty: the campaign is this thread's. Set only by offers made on other screens."`
}

// EnrichBriefOutput is returned to the model after the brief is applied.
type EnrichBriefOutput struct {
	Description    string `json:"description"`
	TargetPersona  string `json:"targetPersona"`
	KeyMessages    string `json:"keyMessages"`
	ToneGuidelines string `json:"toneGuidelines"`
	Applied        bool   `json:"applied"`
	// Grounding is the campaign's sources the new brief drew on; unset when
	// it wasn't written.
	Grounding *assistantkit.Grounding `json:"grounding,omitempty"`
	// Note carries a status when the tool short-circuited without running — e.g.
	// a heavy action already ran this turn. Empty on a normal run.
	Note string `json:"note,omitempty"`
}

// RunContentPlanInput is the runContentPlan tool input.
type RunContentPlanInput struct {
	Exploratory bool `json:"exploratory,omitempty" jsonschema:"description=Set only when the user explicitly wants a plan without the campaign's sources (from general knowledge)."`
	// AssetIDs limit the sources ("use only these"). They are part of the
	// stored offer, so a confirmed plan keeps them.
	AssetIDs []string `json:"assetIds,omitempty" jsonschema:"description=Only these of the campaign's assets are used as sources; ids from getSelection. Omit for the default: the asset open on the user's screen, else all of them."`
	// AllAssets widens a call made on an asset page past that asset.
	AllAssets bool `json:"allAssets,omitempty" jsonschema:"description=Use all the campaign's assets, not only the asset open on the user's screen; set it when the user asks for that."`
	// Language overrides the campaign's language for this plan only.
	Language string `json:"language,omitempty" jsonschema:"description=ISO 639-1. Set ONLY when the user explicitly asks for a language for this request; otherwise leave empty."`
}

// RunContentPlanOutput is returned to the model after a content plan runs.
type RunContentPlanOutput struct {
	// IdeaCount is how many ideas the plan saved; nothing became a post.
	IdeaCount    int                    `json:"ideaCount"`
	WarningCount int                    `json:"warningCount"`
	UsedAssets   []AssetRef             `json:"usedAssets,omitempty"` // Assets that informed the plan
	Grounding    assistantkit.Grounding `json:"grounding"`
	// Note carries a status when the tool short-circuited without running.
	Note string `json:"note,omitempty"`
}

// CampaignPostInfo is a single element of the listCampaignPosts output.
type CampaignPostInfo struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	PlatformID string `json:"platformId,omitempty"`
	Status     string `json:"status"`
}

// GeneratePostsInput is the input for the generatePosts tool. The
// model resolves the timeframe against today's date (shown in context) into an
// ISO window before calling.
type GeneratePostsInput struct {
	Platforms   []string `json:"platforms"             jsonschema:"description=Platform names or ids to generate for, e.g. [\"Threads\"]. Must be platforms the campaign already targets."`
	Phase       string   `json:"phase,omitempty"       jsonschema:"description=Phase name, id, or \"current\"; omit for the current phase."`
	Count       int      `json:"count,omitempty"       jsonschema:"description=Number of posts to add: the exact number the user names (\"add 1 post\"->1, \"5 articles\"->5), or 3 for a vague \"a few\"/\"some\". Always set it; if omitted only 1 post is created. Capped per call."`
	WindowStart string   `json:"windowStart,omitempty" jsonschema:"description=First publish date (ISO YYYY-MM-DD), resolved from the requested timeframe against today."`
	WindowEnd   string   `json:"windowEnd,omitempty"   jsonschema:"description=Last publish date (ISO YYYY-MM-DD). For a single specific date, set this equal to windowStart."`
	PostType    string   `json:"postType,omitempty"    jsonschema:"description=Optional post-type slug (e.g. text-post, article); omit for the platform default."`
	Exploratory bool     `json:"exploratory,omitempty" jsonschema:"description=Set only when the user explicitly wants posts without the campaign's sources (from general knowledge)."`
	// AssetIDs limit the sources ("use only these").
	AssetIDs []string `json:"assetIds,omitempty" jsonschema:"description=Only these of the campaign's assets are used as sources; ids from getSelection. Omit for the default: the asset open on the user's screen, else all of them."`
	// AllAssets widens a call made on an asset page past that asset.
	AllAssets bool `json:"allAssets,omitempty" jsonschema:"description=Use all the campaign's assets, not only the asset open on the user's screen; set it when the user asks for that."`
	// CampaignID names the campaign of an offer made on another screen.
	CampaignID string `json:"campaignId,omitempty" jsonschema:"description=Leave empty: the campaign is this thread's. Set only by offers made on other screens."`
	// Language overrides the campaign's language for these posts only.
	Language string `json:"language,omitempty" jsonschema:"description=ISO 639-1. Set ONLY when the user explicitly asks for a language for this request; otherwise leave empty."`
}

// GeneratePostsOutput is returned to the model after targeted posts are created.
type GeneratePostsOutput struct {
	// IdeaCount is how many ideas were saved; nothing became a post.
	IdeaCount      int                    `json:"ideaCount"`
	RequestedCount int                    `json:"requestedCount"`
	Clamped        bool                   `json:"clamped"` // true when requestedCount exceeded the per-call cap
	PhaseID        string                 `json:"phaseId"`
	PhaseName      string                 `json:"phaseName"`
	Platforms      []string               `json:"platforms"`       // resolved platform names
	Dates          []string               `json:"dates,omitempty"` // Actual publish dates of the created posts, so the model reports them instead of inventing dates
	Warnings       []string               `json:"warnings,omitempty"`
	UsedAssets     []AssetRef             `json:"usedAssets,omitempty"` // Assets that informed the posts
	Grounding      assistantkit.Grounding `json:"grounding"`
	// Note carries a status when the tool short-circuited without running.
	Note string `json:"note,omitempty"`
}

// DraftPostInput is the input for the draftPost tool. The model
// resolves the platform, count, and publish date from the conversation before
// calling; the source material (the research to rewrite) is loaded server-side
// from the chat unless SourceMaterial overrides it.
type DraftPostInput struct {
	Platforms      []string `json:"platforms"                jsonschema:"description=Platform names or ids to draft for, e.g. [\"LinkedIn\"]. Must be platforms the campaign already targets."`
	Count          int      `json:"count,omitempty"          jsonschema:"description=Number of posts to draft per platform: the exact number the user names (\"draft 1 post\"->1, \"3 LinkedIn posts\"->3). Omit for 1. Capped per call."`
	PublishDate    string   `json:"publishDate,omitempty"    jsonschema:"description=Publish date (ISO YYYY-MM-DD) resolved from the requested timeframe against today: a range such as next week is its first day; omit to spread across the next two weeks. Must be today or later. Never ask the user for an exact day."`
	PostType       string   `json:"postType,omitempty"       jsonschema:"description=Optional post-type slug (e.g. text-post, article, thread); thread when the user asks for a thread. Omit for the platform default."`
	SourceMaterial string   `json:"sourceMaterial,omitempty" jsonschema:"description=Optional override source text to turn into posts. Omit to use the research already discussed earlier in this chat (the normal case)."`
	// Instruction is the user's steering for the writer. An offer stores it
	// with the research, so confirming later drafts what was offered.
	Instruction string `json:"instruction,omitempty" jsonschema:"description=Leave empty: the writer is steered by the user's message. Set by the server when it holds the call for the user's yes."`
	// Cited and CitesKnown are the assets the research quoted, kept with it
	// when the call is held for the user's yes.
	Cited      []assistantkit.Source `json:"cited,omitempty"      jsonschema:"description=Leave empty: set by the server when it holds the call for the user's yes."`
	CitesKnown bool                  `json:"citesKnown,omitempty" jsonschema:"description=Leave unset: set by the server when it holds the call for the user's yes."`
}

// DraftPostOutput is returned to the model after drafts are created.
type DraftPostOutput struct {
	PostCount      int        `json:"postCount"`
	RequestedCount int        `json:"requestedCount"`
	Clamped        bool       `json:"clamped"` // true when the request exceeded the per-call cap
	PlatformIDs    []string   `json:"platformIds"`
	Platforms      []string   `json:"platforms"` // resolved platform names
	PhaseID        string     `json:"phaseId"`
	PhaseName      string     `json:"phaseName"`
	Dates          []string   `json:"dates,omitempty"` // actual publish dates of the created posts
	Warnings       []string   `json:"warnings,omitempty"`
	UsedAssets     []AssetRef `json:"usedAssets,omitempty"`
	// Posts are the drafts made, by platform.
	Posts []PostRef `json:"posts,omitempty"`
	// Grounding is the assets the research quoted; unset when they aren't
	// known (pasted material, or an answer saved before they were kept).
	Grounding *assistantkit.Grounding `json:"grounding,omitempty"`
	// Note carries a status when the tool short-circuited without running — a
	// heavy action already ran this turn, or there's no research to
	// draft from.
	Note string `json:"note,omitempty"`
}

// SetCampaignDatesInput is the input for the setCampaignDates tool.
// The model resolves relative phrasing ("beginning of July") against today.
type SetCampaignDatesInput struct {
	StartDate string `json:"startDate,omitempty" jsonschema:"description=New campaign start date (ISO YYYY-MM-DD); omit to leave it unchanged."`
	EndDate   string `json:"endDate,omitempty"   jsonschema:"description=New campaign end date (ISO YYYY-MM-DD); omit to leave it unchanged."`
	// ClearEndDate removes the end date, so the campaign runs on with none.
	ClearEndDate bool `json:"clearEndDate,omitempty" jsonschema:"description=True to remove the end date so the campaign runs on with no end (an ongoing campaign); leave endDate out then."`
}

// SetCampaignDatesOutput is returned to the model after the dates are saved.
type SetCampaignDatesOutput struct {
	StartDate string `json:"startDate"`
	// EndDate is empty when the campaign has no end date.
	EndDate           string `json:"endDate"`
	PostsOutsideRange int    `json:"postsOutsideRange"` // eligible (draft/ready) posts now dated outside the new range
	// Note says what the change leaves undone, e.g. that the campaign can't
	// be planned without an end date.
	Note string `json:"note,omitempty"`
}

// RedistributePostsOutput is returned to the model after redistribution.
type RedistributePostsOutput struct {
	PostsUpdated int `json:"postsUpdated"`
	PhaseCount   int `json:"phaseCount"`
}

// CheckPostsInput is the input for the checkPostsConsistency tool.
type CheckPostsInput struct {
	Max int `json:"max,omitempty" jsonschema:"description=Optional cap on how many posts to review; omit for the default."`
}

// AskCampaignAssetsInput is the input for the askCampaignAssets read tool.
type AskCampaignAssetsInput struct {
	Query string `json:"query" jsonschema:"description=The question to answer from the campaign's attached assets, e.g. 'what does the pricing PDF say about enterprise tiers?'"`
	// AssetIDs limit the search ("in these").
	AssetIDs []string `json:"assetIds,omitempty" jsonschema:"description=Search only these of the campaign's assets; ids from getSelection. Omit for the default: the asset open on the user's screen, else all of them."`
	// AllAssets widens a question asked on an asset page past that asset.
	AllAssets bool `json:"allAssets,omitempty" jsonschema:"description=Search all the campaign's assets, not only the asset open on the user's screen."`
}

// AskCampaignAssetsOutput returns the asset excerpts most relevant to the query
// for the planner to answer from.
type AskCampaignAssetsOutput struct {
	Excerpts  []AssetExcerpt `json:"excerpts"`
	Available bool           `json:"available"`      // false when asset search could not run
	Note      string         `json:"note,omitempty"` // status when excerpts is empty
	// OpenAssetOnly says only the asset open on the user's screen was
	// searched, the default on its page.
	OpenAssetOnly bool `json:"openAssetOnly,omitempty"`
}

// OpenAddSourceInput is the way in to open: the upload, a page's import, or
// both.
type OpenAddSourceInput struct {
	Via assistant.AddSourceVia `json:"via,omitempty" jsonschema:"enum=upload,enum=page,description=upload opens the file upload; page the import of a web page; omit to offer both"`
}

// OpenAddSourceOutput says whether the Assets tab was opened for the user
// to add a source.
type OpenAddSourceOutput struct {
	Opened bool   `json:"opened"`
	Note   string `json:"note"`
}

// toolOpenAddSource opens the campaign's Assets tab for the user to add a
// source; outside the assistant's chat there is no screen to drive, so it
// says where to go instead.
func toolOpenAddSource(ctx context.Context, in OpenAddSourceInput) (*OpenAddSourceOutput, error) {
	st := getRequestState(ctx)
	if err := assistant.OpenAddSource(ctx, st.campaignID, in.Via, waitingOn(ctx)); err != nil {
		return &OpenAddSourceOutput{Note: "Open the campaign's Assets tab to upload a document or import a link."}, nil
	}
	return &OpenAddSourceOutput{Opened: true, Note: "The campaign's Assets tab is open to upload a document or import a link. Once it is read, the request waiting on it is offered again, drawing on it."}, nil
}

// AssetExcerpt is one relevant chunk of an attached asset.
type AssetExcerpt struct {
	AssetID string `json:"assetId"`
	Title   string `json:"title"`
	Pages   string `json:"pages,omitempty"`
	Text    string `json:"text"`
}

// ── Tool registration ────────────────────────────────────────────────────────

type toolSet struct {
	openAddSource           ai.ToolRef
	runContentPlan          ai.ToolRef
	enrichBrief             ai.ToolRef
	listCampaignPosts       ai.ToolRef
	getCampaignOverview     ai.ToolRef
	generatePosts           ai.ToolRef
	draftPost               ai.ToolRef
	setCampaignDates        ai.ToolRef
	redistributePosts       ai.ToolRef
	checkBrief              ai.ToolRef
	checkPostsConsistency   ai.ToolRef
	askCampaignAssets       ai.ToolRef
	updateCampaignPlatforms ai.ToolRef
	setCampaignGoal         ai.ToolRef
	replaceWeakestDrafts    ai.ToolRef

	reg *assistantkit.Registry
}

// defineTools registers the campaign tools on g and builds their registry,
// in the order the model is given them.
func defineTools(g *genkit.Genkit) (*toolSet, error) {
	runContentPlan := genkit.DefineTool(g, "runContentPlan",
		"Plans the campaign's content: a set of ideas across its platforms and phases, each with a thesis and a suggested platform, post type, phase and date, saved to the campaign's ideas. "+
			"No post is created: the user picks ideas and compiles or drafts them. Call this when the user asks to generate, create, or regenerate a content plan. Returns how many ideas were saved.",
		onOpenAsset(func(in *RunContentPlanInput) (*[]string, bool) { return &in.AssetIDs, in.AllAssets || in.Exploratory },
			assistantkit.Gated("runContentPlan", contentPlanGate,
				assistantkit.Wrap(func(ctx context.Context, in RunContentPlanInput) (*RunContentPlanOutput, error) {
					return toolRunContentPlan(ctx, in)
				}, contentPlanInvalid))),
		ai.WithStrictSchema(false),
	)

	enrichBrief := genkit.DefineTool(g, "enrichBrief",
		"Improves the campaign brief (description, target persona, key messages, tone guidelines) and saves it to the campaign automatically. "+
			"An existing brief is edited in place — its subject, voice and tone guidelines are kept; an empty brief is drafted from the campaign's title and type. "+
			"Call this when the user asks to enrich, improve, refine, or rewrite the brief. Pass the user's steering as instruction when they give any. "+
			"Returns the applied brief: compare it with the brief in your context before describing what changed.",
		assistantkit.Wrap(func(ctx context.Context, in EnrichBriefInput) (*EnrichBriefOutput, error) {
			return toolEnrichBrief(ctx, in)
		}, enrichBriefInvalid),
		ai.WithStrictSchema(false),
	)

	listCampaignPosts := genkit.DefineTool(g, "listCampaignPosts",
		"Lists the campaign's existing posts with their id, title, platform, and status. Use it to answer questions about what's already in the campaign. Takes no arguments.",
		assistantkit.Wrap(func(ctx context.Context, _ struct{}) ([]CampaignPostInfo, error) {
			return toolListCampaignPosts(ctx)
		}),
		ai.WithStrictSchema(false),
	)

	getCampaignOverview := genkit.DefineTool(g, "getCampaignOverview",
		"Returns a quick overview of the campaign: its phases (with per-phase post counts) and how the content is distributed by status, platform, and content type. "+
			"Use it for questions like 'give me a quick overview', 'how is the content distributed', 'which phase has the most/least content', or 'what's the state of this campaign'. Takes no arguments.",
		assistantkit.Wrap(func(ctx context.Context, _ struct{}) (*overview.Overview, error) {
			return toolGetCampaignOverview(ctx)
		}),
		ai.WithStrictSchema(false),
	)

	generatePosts := genkit.DefineTool(g, "generatePosts",
		"Plans a few NEW ideas for a specific platform, phase, and timeframe — e.g. 'add a few Threads posts in the current phase for the upcoming weeks' — saved to the campaign's ideas with that plan. "+
			"Different from runContentPlan (which plans the WHOLE campaign across all platforms/phases). Only platforms the campaign already targets are allowed. "+
			"Resolve the requested timeframe into windowStart/windowEnd (ISO dates) using today's date shown in the context. Returns how many ideas were saved; no post is created.",
		onOpenAsset(func(in *GeneratePostsInput) (*[]string, bool) { return &in.AssetIDs, in.AllAssets || in.Exploratory },
			assistantkit.Gated("generatePosts", generatePostsGate,
				func(ctx *ai.ToolContext, in GeneratePostsInput) (assistantkit.Outcome[GeneratePostsOutput], error) {
					return toolGeneratePosts(ctx, in)
				})),
		ai.WithStrictSchema(false),
	)

	draftPost := genkit.DefineTool(g, "draftPost",
		"Turns research or an answer already given in THIS chat (an askCampaignAssets answer, or your own explanation of the topic) into one or more finished, ready-to-publish post drafts — full copy, not a bullet outline — for a specific platform. "+
			"Call this when the user asks to 'create/write/draft a post with this info / from this research / based on that' after you've answered a question about the campaign or its topic. "+
			"Different from generatePosts (which produces terse draft-thesis outlines for bulk planning) and runContentPlan (which regenerates the whole plan). Only platforms the campaign already targets are allowed. "+
			"Resolve the publish date to ISO YYYY-MM-DD against today's date shown in the context; omit it to spread across the next two weeks. Set count to the number the user asks for. "+
			"The research is loaded automatically from the conversation — do NOT paste it back; pass sourceMaterial only when the user supplied fresh material in this very message. Returns how many posts were drafted.",
		snapshotDraft(assistantkit.Gated("draftPost", draftPostGate,
			func(ctx *ai.ToolContext, in DraftPostInput) (assistantkit.Outcome[DraftPostOutput], error) {
				return toolDraftPost(ctx, in)
			})),
		ai.WithStrictSchema(false),
	)

	setCampaignDates := genkit.DefineTool(g, "setCampaignDates",
		"Changes the campaign's start and/or end date. Call this when the user asks to move, shift, extend, or shorten the campaign's dates (e.g. 'move the campaign end to the beginning of July', 'push the start to next Monday'). "+
			"Resolve any relative phrasing into ISO YYYY-MM-DD dates using today's date shown in the context; pass only the field(s) that change. The change is saved automatically. "+
			"If the reply reports posts now outside the new range, offer to redistribute them (do not redistribute unless the user asks).",
		assistantkit.Wrap(func(ctx context.Context, in SetCampaignDatesInput) (*SetCampaignDatesOutput, error) {
			return toolSetCampaignDates(ctx, in)
		}),
		ai.WithStrictSchema(false),
	)

	redistributePosts := genkit.DefineTool(g, "redistributePosts",
		"Redistributes the publish dates of the campaign's non-published posts (drafts and ready-for-publish) evenly across the campaign timeline, phase by phase. "+
			"Call this when the user asks to redistribute, re-spread, rebalance, or re-schedule the drafts / unpublished posts. It never moves already-scheduled or published posts. Takes no arguments.",
		assistantkit.Gated("redistributePosts", redistributeGate,
			assistantkit.Wrap(func(ctx context.Context, _ struct{}) (*RedistributePostsOutput, error) {
				return toolRedistributePosts(ctx)
			})),
		ai.WithStrictSchema(false),
	)

	checkBrief := genkit.DefineTool(g, "checkBrief",
		"Reviews the campaign brief for internal consistency and completeness (goal alignment, persona, key messages, tone) and returns specific findings with suggestions. "+
			"Read-only — it does NOT change the brief. Call it when the user asks to check/review the brief or whether it's consistent. Takes no arguments. "+
			"Each finding comes with its brief edit already offered (proposalId) for the user to confirm; don't call enrichBrief yourself. Findings the user dismissed are left out and counted.",
		assistantkit.Wrap(func(ctx context.Context, _ struct{}) (*ReviewOutput, error) {
			return toolCheckBrief(ctx)
		}, consistencyInvalid),
		ai.WithStrictSchema(false),
	)

	checkPostsConsistency := genkit.DefineTool(g, "checkPostsConsistency",
		"Checks whether the campaign's non-published posts follow the brief (persona, key messages, tone) and returns per-post findings for the ones that drift. "+
			"Read-only — it does NOT change any post. Call it when the user asks whether the posts match/follow the brief. Only the first N posts are checked (report the cap when it applies). "+
			"Each finding comes with its fixes: a rewrite already offered (proposalId), and opening the post. Findings the user dismissed are left out and counted.",
		assistantkit.Wrap(func(ctx context.Context, in CheckPostsInput) (*ReviewOutput, error) {
			return toolCheckPostsConsistency(ctx, in)
		}, consistencyInvalid),
		ai.WithStrictSchema(false),
	)

	askCampaignAssets := genkit.DefineTool(g, "askCampaignAssets",
		"Answers a question grounded in the campaign's attached assets (uploaded PDFs, markdown, etc.). "+
			"Call this when the user asks what an attached asset says or wants facts pulled from the campaign's assets — e.g. \"what does the pricing PDF say about enterprise tiers?\". "+
			"Read-only: it returns the most relevant excerpts (with asset title + page) for you to answer from; it does NOT generate posts. "+
			"If the result reports available:false or no excerpts, tell the user you couldn't search / find matching asset content.",
		assistantkit.Wrap(func(ctx context.Context, in AskCampaignAssetsInput) (*AskCampaignAssetsOutput, error) {
			return toolAskCampaignAssets(ctx, in)
		}),
		ai.WithStrictSchema(false),
	)

	updateCampaignPlatforms := genkit.DefineTool(g, "updateCampaignPlatforms",
		"Adds platforms to the campaign, or post types to a platform it already targets, and removes platforms or post types, checked against the platforms Ogen publishes to. "+
			"It is proposed for the user to confirm before anything changes. Posts on what it removes stay as they are.",
		assistantkit.Gated("updateCampaignPlatforms", updatePlatformsGate, assistantkit.Wrap(toolUpdateCampaignPlatforms)),
		ai.WithStrictSchema(false),
	)

	setCampaignGoal := genkit.DefineTool(g, "setCampaignGoal",
		"Sets the campaign's goal: how many posts per goal period (its week or month). It is proposed for the user to confirm before anything changes, and can be undone.",
		assistantkit.Gated("setCampaignGoal", setCampaignGoalGate, toolSetCampaignGoalFunc),
		ai.WithStrictSchema(false),
	)
	replaceWeakestDrafts := genkit.DefineTool(g, "replaceWeakestDrafts",
		"Drafts posts and deletes as many of the campaign's weakest drafts. Only an offer the budget guard made runs it, once the user confirms.",
		assistantkit.Gated("replaceWeakestDrafts", replaceDraftsGate, toolReplaceDraftsFunc),
		ai.WithStrictSchema(false),
	)

	openAddSource := genkit.DefineTool(g, "openAddSource",
		"Opens the campaign's Assets tab ready for the user to upload a document or import a link as a source.",
		assistantkit.Wrap(func(ctx context.Context, in OpenAddSourceInput) (*OpenAddSourceOutput, error) {
			return toolOpenAddSource(ctx, in)
		}),
		ai.WithStrictSchema(false),
	)

	t := &toolSet{
		openAddSource:           openAddSource,
		runContentPlan:          runContentPlan,
		enrichBrief:             enrichBrief,
		listCampaignPosts:       listCampaignPosts,
		getCampaignOverview:     getCampaignOverview,
		generatePosts:           generatePosts,
		draftPost:               draftPost,
		setCampaignDates:        setCampaignDates,
		redistributePosts:       redistributePosts,
		setCampaignGoal:         setCampaignGoal,
		replaceWeakestDrafts:    replaceWeakestDrafts,
		checkBrief:              checkBrief,
		checkPostsConsistency:   checkPostsConsistency,
		askCampaignAssets:       askCampaignAssets,
		updateCampaignPlatforms: updateCampaignPlatforms,
	}
	reg, err := newToolRegistry(t)
	if err != nil {
		return nil, err
	}
	t.reg = reg
	return t, nil
}

// ── Tool implementations ─────────────────────────────────────────────────────

// toolRunContentPlan generates and saves a full content plan, from the
// campaign's sources unless the call is exploratory.
func toolRunContentPlan(ctx context.Context, in RunContentPlanInput) (*RunContentPlanOutput, error) {
	st := getRequestState(ctx)
	if !st.reserveHeavy(ctx) {
		return &RunContentPlanOutput{Note: heavySkipNote}, nil
	}
	if st.contentPlan == nil {
		return nil, fmt.Errorf("content plan generation is not available")
	}

	// Generate from the campaign's attached assets when it has any, unless
	// the user asked to go ahead without them.
	if !in.Exploratory {
		ensureCampaignAssetUse(ctx, st)
	}

	emit(st.onEvent, SSEEventContentPlanStarted, ContentPlanStartedEventPayload{})

	// Forward the sub-flow's native events, namespaced, so the client sees
	// posts stream in live while the tool runs (execution-time optimisation).
	nested := content_plan.OnEventFunc(func(name content_plan.SSEEventKind, data any) {
		switch name {
		case content_plan.SSEEventStep:
			emit(st.onEvent, SSEEventContentPlanStep, data)
		case content_plan.SSEEventIdea:
			emit(st.onEvent, SSEEventContentPlanIdea, data)
		case content_plan.SSEEventWarning:
			emit(st.onEvent, SSEEventContentPlanWarning, data)
			// nested complete/error are handled at the tool-return level below.
		}
	})

	resp, err := st.contentPlan(explore(ctx, in.Exploratory), content_plan.ContentPlanRequest{CampaignID: st.campaignID, AssetIDs: in.AssetIDs, LanguageOverride: languageOverride(ctx, in.Language)}, nested)
	if err != nil {
		return nil, err
	}

	// Report which attached assets informed the plan.
	used := toAssetRefs(resp.UsedAssets)
	if len(used) > 0 {
		emit(st.onEvent, SSEEventAssetsUsed, AssetsUsedEventPayload{Assets: used})
	}

	res := &ContentPlanResult{IdeaCount: len(resp.Ideas), Warnings: resp.Warnings, UsedAssets: used, Grounding: traced(ctx, st, groundingOf(in.Exploratory, used, resp.Ideas)), Language: resp.Language}
	st.contentPlanResult = res
	st.recordWrite(actionContentPlan)
	return &RunContentPlanOutput{IdeaCount: res.IdeaCount, WarningCount: len(res.Warnings), UsedAssets: used, Grounding: res.Grounding}, nil
}

// languageOverride turns the language a tool call names into a catalog code.
// One the catalog doesn't know is dropped, so the plan falls back to the
// campaign's language rather than failing.
func languageOverride(ctx context.Context, requested string) string {
	code, ok := language.Normalize(requested)
	if !ok {
		slog.WarnContext(ctx, "dropping an unsupported language override", logging.AttrComponent, logComponent, "language", requested)
		return ""
	}
	return code
}

// toAssetRefs maps the content_plan provenance list into the assistant's local
// AssetRef type for SSE events + tool output.
func toAssetRefs(in []content_plan.AssetRef) []AssetRef {
	if len(in) == 0 {
		return nil
	}
	out := make([]AssetRef, len(in))
	for i, a := range in {
		out[i] = AssetRef{ID: a.ID, Title: a.Title}
	}
	return out
}

func toolEnrichBrief(ctx context.Context, in EnrichBriefInput) (*EnrichBriefOutput, error) {
	st := getRequestState(ctx)
	if err := st.sameCampaign(in.CampaignID); err != nil {
		return nil, err
	}
	if !st.reserveHeavy(ctx) {
		return &EnrichBriefOutput{Applied: false, Note: heavySkipNote}, nil
	}
	if st.enrichBrief == nil {
		return nil, fmt.Errorf("brief enrichment is not available")
	}

	emit(st.onEvent, SSEEventEnrichBriefStarted, EnrichBriefStartedEventPayload{Instruction: in.Instruction}) //nolint:staticcheck // S1016: keep the tool-input schema decoupled from the SSE payload

	nested := enrich_brief.OnEventFunc(func(name enrich_brief.SSEEventKind, data any) {
		switch name {
		case enrich_brief.SSEEventDescriptionDelta:
			emit(st.onEvent, SSEEventEnrichBriefDescriptionDelta, data)
		case enrich_brief.SSEEventPersonaDelta:
			emit(st.onEvent, SSEEventEnrichBriefPersonaDelta, data)
		case enrich_brief.SSEEventMessagesDelta:
			emit(st.onEvent, SSEEventEnrichBriefMessagesDelta, data)
		case enrich_brief.SSEEventToneDelta:
			emit(st.onEvent, SSEEventEnrichBriefToneDelta, data)
		}
	})

	resp, err := st.enrichBrief(ctx, enrich_brief.EnrichBriefRequest{
		CampaignID:  st.campaignID,
		Instruction: in.Instruction,
	}, nested)
	if err != nil {
		return nil, err
	}

	// Auto-apply: write the enriched brief straight to the campaign.
	// The four fields map 1:1 to EnrichBriefResponse. Update is tenant-scoped
	// via the TenantScoped BeforeUpdate hook.
	c := st.campaign
	before := assistantundo.CampaignBrief(c)
	fields := briefChanges(c, resp)
	c.Description = resp.Description
	c.TargetPersona = resp.TargetPersona
	c.KeyMessages = resp.KeyMessages
	c.ToneGuidelines = resp.ToneGuidelines
	c.UpdatedAt = time.Now().UTC()
	if err := st.repos.Campaigns.Update(ctx, c); err != nil {
		return nil, fmt.Errorf("apply enriched brief: %w", err)
	}

	sources := make([]assistantkit.Source, len(resp.Sources))
	for i, src := range resp.Sources {
		sources[i] = assistantkit.Source{ID: src.ID, Title: src.Title, AnalysisID: src.AnalysisID}
	}
	grounding := assistantkit.GroundingFrom(sources).Because(assistantkit.UngroundedBy(resp.Offered))
	st.briefResult = &BriefResult{Applied: true, UndoID: st.logChange(ctx, models.AssistantActionCampaignBrief, before, assistantundo.CampaignBrief(c)), Grounding: &grounding, Fields: fields}
	st.recordWrite(actionBriefEnriched)
	return &EnrichBriefOutput{
		Description:    resp.Description,
		TargetPersona:  resp.TargetPersona,
		KeyMessages:    resp.KeyMessages,
		ToneGuidelines: resp.ToneGuidelines,
		Applied:        true,
		Grounding:      &grounding,
	}, nil
}

// briefChanges is each brief field the enriched brief rewrites, in the
// brief's order, with its new value.
func briefChanges(c *models.Campaign, resp *enrich_brief.EnrichBriefResponse) []BriefField {
	var out []BriefField
	for _, f := range []struct{ field, was, now string }{
		{"description", c.Description, resp.Description},
		{"targetPersona", c.TargetPersona, resp.TargetPersona},
		{"keyMessages", c.KeyMessages, resp.KeyMessages},
		{"toneGuidelines", c.ToneGuidelines, resp.ToneGuidelines},
	} {
		if strings.TrimSpace(f.now) != strings.TrimSpace(f.was) {
			out = append(out, BriefField{Field: f.field, Value: f.now})
		}
	}
	return out
}

func toolListCampaignPosts(ctx context.Context) ([]CampaignPostInfo, error) {
	st := getRequestState(ctx)
	posts, err := st.repos.Posts.ListByCampaign(ctx, st.campaignID)
	if err != nil {
		return nil, fmt.Errorf("list campaign posts: %w", err)
	}
	out := make([]CampaignPostInfo, 0, len(posts))
	for _, p := range posts {
		out = append(out, CampaignPostInfo{
			ID:         p.ID,
			Title:      p.Title,
			PlatformID: p.PlatformID,
			Status:     string(p.Status),
		})
	}
	return out, nil
}

func toolGetCampaignOverview(ctx context.Context) (*overview.Overview, error) {
	st := getRequestState(ctx)
	if st.overview == nil {
		return nil, fmt.Errorf("campaign overview is not available")
	}
	return st.overview.Overview(ctx, st.campaignID)
}

// toolGeneratePosts adds targeted draft posts for the requested platforms,
// phase and window. Problems the user can correct come back as refusals, not
// errors, so the planner can relay them.
func toolGeneratePosts(ctx context.Context, in GeneratePostsInput) (assistantkit.Outcome[GeneratePostsOutput], error) {
	st := getRequestState(ctx)
	if st.generatePosts == nil {
		return assistantkit.Outcome[GeneratePostsOutput]{}, fmt.Errorf("targeted post generation is not available")
	}
	if err := st.sameCampaign(in.CampaignID); err != nil {
		return softGenerateFailure(err)
	}
	campaign := st.campaign
	now := time.Now().UTC()
	// The engines compare post types trimmed.
	in.PostType = strings.TrimSpace(in.PostType)

	// Resolve platform names/ids against the campaign's target platforms
	// (CON-114 "stay in scope"). A non-target platform is user-correctable, so it
	// fails soft rather than aborting the whole turn. Resolved BEFORE the
	// heavy-action reservation so a user-correctable decline never burns the slot.
	platformIDs, platformNames, err := resolveTargetPlatforms(campaign, in.Platforms)
	if err != nil {
		return softGenerateFailure(err)
	}
	if reason, alts, bad := unsupportedPostType(campaign, platformIDs, in.PostType, false); bad {
		return assistantkit.Refuse[GeneratePostsOutput](reason, alts...), nil
	}

	// Resolve the phase — "current"/empty derives from the campaign timeline.
	phaseID, phaseName, err := resolvePhase(campaign, in.Phase, now)
	if err != nil {
		return softGenerateFailure(err)
	}

	// Count: honor an explicit number exactly (so "add 1 post" yields 1); fall
	// back to 1 (the safe minimum) when the model omitted it; clamp to the
	// per-call cap. Extracted as resolveGenerateCount for unit testing.
	count, requested, clamped := resolveGenerateCount(in.Count, st.maxGeneratePosts)

	// Window: default to the next 14 days when omitted; validate otherwise.
	// resolveWindow only rejects model-supplied window problems (a past date, a
	// bad range, malformed ISO) — all user-correctable — so it fails soft
	// instead of aborting the turn with a raw "model call failed".
	windowStart, windowEnd, err := resolveWindow(in.WindowStart, in.WindowEnd, now)
	if err != nil {
		return softGenerateFailure(err)
	}
	// A lone post has nothing to spread across a 14-day window, so "generate 1
	// for Jul 22" must land ON Jul 22 — not the window's midpoint. When the model
	// gave only a start for a single post, collapse the derived range to that day
	// so validation pins the publish date exactly.
	windowEnd = singlePostWindowEnd(windowStart, windowEnd, in.WindowEnd, count)

	// Reserve the turn's single heavy-action slot only now — after every
	// user-correctable validation has passed — so a mis-routed or invalid
	// generatePosts that fails soft above never burns the slot for a legitimate
	// heavy tool in the same turn (CON-216, mirroring draftPost's late
	// reservation). The reservation still precedes st.generatePosts, so two heavy
	// tools dispatched in parallel can never both generate.
	if !st.reserveHeavy(ctx) {
		return assistantkit.OK(GeneratePostsOutput{Note: heavySkipNote}), nil
	}

	// Generate from the campaign's attached assets when it has any. After
	// the reservation so a soft-failed or slot-skipped turn never flips UseAssets
	// in the DB for work that isn't going to run. An exploratory call leaves
	// the setting alone.
	if !in.Exploratory {
		ensureCampaignAssetUse(ctx, st)
	}

	emit(st.onEvent, SSEEventGeneratePostsStarted, GeneratePostsStartedEventPayload{
		PlatformIDs: platformIDs,
		PhaseID:     phaseID,
		Count:       count,
	})

	// Forward the engine's nested events, namespaced.
	nested := content_plan.OnEventFunc(func(name content_plan.SSEEventKind, data any) {
		switch name {
		case content_plan.SSEEventStep:
			emit(st.onEvent, SSEEventGeneratePostsStep, data)
		case content_plan.SSEEventIdea:
			emit(st.onEvent, SSEEventGeneratePostsIdea, data)
		case content_plan.SSEEventWarning:
			emit(st.onEvent, SSEEventGeneratePostsWarning, data)
		}
	})

	resp, err := st.generatePosts(explore(ctx, in.Exploratory), content_plan.GeneratePostsRequest{
		CampaignID:  st.campaignID,
		PlatformIDs: platformIDs,
		PhaseID:     phaseID,
		Count:       count,
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
		PostType:    in.PostType,
		AssetIDs:    in.AssetIDs,
		// The override is the user's for this request only; nothing saves it.
		LanguageOverride: languageOverride(ctx, in.Language),
	}, nested)
	if ve, ok := errors.AsType[*content_plan.ValidationError](err); ok {
		return assistantkit.Refuse[GeneratePostsOutput](ve.Msg), nil
	}
	if err != nil {
		return assistantkit.Outcome[GeneratePostsOutput]{}, err
	}

	// Report which attached assets informed the generated posts.
	used := toAssetRefs(resp.UsedAssets)
	if len(used) > 0 {
		emit(st.onEvent, SSEEventAssetsUsed, AssetsUsedEventPayload{Assets: used})
	}

	grounding := traced(ctx, st, groundingOf(in.Exploratory, used, resp.Ideas))
	st.generatedPostsResult = &GeneratedPostsResult{
		IdeaCount:   len(resp.Ideas),
		PlatformIDs: platformIDs,
		PhaseID:     phaseID,
		Warnings:    resp.Warnings,
		UsedAssets:  used,
		Grounding:   grounding,
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
		Language:    resp.Language,
		UndoID:      st.logIdeasCreated(ctx, resp.Ideas),
	}
	st.recordWrite(actionPostsGenerated)
	return assistantkit.OK(GeneratePostsOutput{
		IdeaCount:      len(resp.Ideas),
		RequestedCount: requested,
		Clamped:        clamped,
		PhaseID:        phaseID,
		PhaseName:      phaseName,
		Platforms:      platformNames,
		Dates:          publishDatesOf(resp.Ideas),
		Warnings:       resp.Warnings,
		UsedAssets:     used,
		Grounding:      grounding,
	}), nil
}

// noDraftSourceNote steers the planner to ask the user to research first when
// there's no source material to draft from.
const noDraftSourceNote = "There's no research in this chat to turn into a post yet. Ask me a question about the campaign's assets first (or paste the material into your message), then I'll draft a post from it."

// toolDraftPost turns research already discussed in the chat into finished,
// content-first post drafts. It loads the source material server-side
// (the latest assistant answer, or a paste-in override), resolves the platform /
// phase / count / date with the same helpers as generatePosts, then runs the
// Sonnet draft_post flow once per platform and persists each draft content-first.
func toolDraftPost(ctx context.Context, in DraftPostInput) (assistantkit.Outcome[DraftPostOutput], error) {
	st := getRequestState(ctx)
	if st.draftPost == nil {
		return assistantkit.Outcome[DraftPostOutput]{}, fmt.Errorf("post drafting is not available")
	}
	campaign := st.campaign
	now := time.Now().UTC()
	// The engines compare post types trimmed.
	in.PostType = strings.TrimSpace(in.PostType)

	// Source material: an explicit override, else the latest research answer from
	// earlier in this chat. Resolved BEFORE the heavy-action reservation so a
	// no-source decline (a graceful non-error return, unlike the other heavy
	// tools) leaves the turn's single heavy slot free for another heavy tool.
	source := draftSource{text: in.SourceMaterial, cited: in.Cited, known: in.CitesKnown}
	if !in.CitesKnown {
		var err error
		if source, err = resolveDraftSource(ctx, st, in.SourceMaterial); err != nil {
			return assistantkit.Outcome[DraftPostOutput]{}, err
		}
	}
	if strings.TrimSpace(source.text) == "" {
		return assistantkit.Refuse[DraftPostOutput](noDraftSourceNote), nil
	}

	// Reuse the generatePosts resolvers verbatim. A non-target platform,
	// unknown phase, or past/invalid date is user-correctable, so it fails soft
	// — a zero-post warning the planner relays — rather than aborting the
	// turn; these run before the heavy-action reservation, so they never burn the slot.
	platformIDs, platformNames, err := resolveTargetPlatforms(campaign, in.Platforms)
	if err != nil {
		return softDraftFailure(err)
	}
	if reason, alts, bad := unsupportedPostType(campaign, platformIDs, in.PostType, true); bad {
		return assistantkit.Refuse[DraftPostOutput](reason, alts...), nil
	}
	// draftPost always targets the current phase — it drafts "now", from what was
	// just discussed. (A future revision can accept an explicit phase.)
	phaseID, phaseName, err := resolvePhase(campaign, "", now)
	if err != nil {
		return softDraftFailure(err)
	}
	// A single publish date: pin both window bounds to it so N posts land on that
	// day; omitted → the next two weeks, across which the flow spreads them.
	windowStart, windowEnd, err := resolveWindow(in.PublishDate, in.PublishDate, now)
	if err != nil {
		return softDraftFailure(err)
	}

	// Reserve the turn's single heavy-action slot only now — after source and
	// input validation succeed — so a no-source or invalid-input decline above
	// never burns the slot for a later heavy tool. The reservation still
	// precedes every st.draftPost flow call, so two heavy tools dispatched in
	// parallel can never both generate.
	if !st.reserveHeavy(ctx) {
		return assistantkit.OK(DraftPostOutput{Note: heavySkipNote}), nil
	}

	maxN := st.draftCap()
	perPlatform, requested, clamped := resolveGenerateCount(in.Count, maxN)
	var grounding *assistantkit.Grounding
	if source.known {
		grounding = new(traced(ctx, st, assistantkit.GroundingFrom(source.cited).Because(ungroundedReason(ctx))))
	}
	used := make([]AssetRef, len(source.cited))
	usedIDs := make([]string, len(source.cited))
	for i, c := range source.cited {
		used[i], usedIDs[i] = AssetRef{ID: c.ID, Title: c.Title}, c.ID
	}

	emit(st.onEvent, SSEEventDraftPostStarted, DraftPostStartedEventPayload{
		PlatformIDs: platformIDs,
		Count:       perPlatform,
	})

	nested := forwardDraftEvents(st.onEvent)

	// One flow call per platform, run concurrently. The shared budget is split
	// up front so the total across all platforms never exceeds the per-call cap.
	counts, splitClamped := splitDraftBudget(len(platformIDs), perPlatform, maxN)
	clamped = clamped || splitClamped
	resps := make([]*draft_post.DraftPostResponse, len(platformIDs))
	// A platform the engine refuses doesn't stop the others: each saves its
	// posts as it writes them, so their work is reported with the refusal.
	refusals := make([]string, len(platformIDs))
	var g errgroup.Group
	g.SetLimit(maxParallelDrafts)
	for i, pid := range platformIDs {
		if counts[i] == 0 {
			continue
		}
		g.Go(func() error {
			resp, err := st.draftPost(ctx, draft_post.DraftPostRequest{
				CampaignID:     st.campaignID,
				PlatformID:     pid,
				PostType:       in.PostType,
				Count:          counts[i],
				SourceMaterial: source.text,
				Instruction:    cmp.Or(in.Instruction, st.instruction),
				WindowStart:    windowStart,
				WindowEnd:      windowEnd,
				PhaseID:        phaseID,
				UsedAssetIDs:   usedIDs,
				// Pasted material, or an answer whose quoted assets weren't
				// kept, says nothing of its sources, so its grounding isn't
				// claimed either way.
				SourcesUnknown: !source.known,
			}, nested)
			resps[i] = resp
			if ve, ok := errors.AsType[*draft_post.ValidationError](err); ok {
				refusals[i] = platformNames[i] + ": " + ve.Msg
				return nil
			}
			return err
		})
	}
	err = g.Wait()
	rows, allDates, allWarn := tallyDrafts(resps, platformNames)
	// The drafts the other platforms saved are scored even when one failed.
	st.scoreDrafts(ctx, rows)
	if err != nil {
		return assistantkit.Outcome[DraftPostOutput]{}, err
	}

	total := len(rows)
	refused := slices.DeleteFunc(refusals, func(r string) bool { return r == "" })
	if total == 0 && len(refused) > 0 {
		return assistantkit.Refuse[DraftPostOutput](strings.Join(refused, "; ")), nil
	}
	allWarn = append(allWarn, refused...)

	st.draftPostResult = &DraftPostResult{
		PostCount:   total,
		PlatformIDs: platformIDs,
		PhaseID:     phaseID,
		Dates:       allDates,
		Warnings:    allWarn,
		UsedAssets:  used,
		Grounding:   grounding,
		Posts:       rows,
	}
	st.recordWrite(actionPostDrafted)
	return assistantkit.OK(DraftPostOutput{
		PostCount:      total,
		RequestedCount: requested,
		Clamped:        clamped,
		PlatformIDs:    platformIDs,
		Platforms:      platformNames,
		PhaseID:        phaseID,
		PhaseName:      phaseName,
		Dates:          allDates,
		Warnings:       allWarn,
		UsedAssets:     used,
		Posts:          draftedRefs(resps, platformNames),
		Grounding:      grounding,
	}), nil
}

// scoreDrafts queues the new drafts for scoring, so their cards can show a
// fit once it is known.
func (st *requestState) scoreDrafts(ctx context.Context, rows []DraftedRow) {
	for _, r := range rows {
		st.qualityAuto.Schedule(ctx, &models.Post{ID: r.ID, TenantScoped: models.TenantScoped{TenantID: st.campaign.TenantID}, Status: models.PostStatusDraft}, models.QualityTriggerDrafted)
	}
}

// PostRef names a post on a result card: its title, its platform, and its
// quality score when it has one.
type PostRef struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Platform string `json:"platform"`
	// FitPct is the post's overall quality score, 0–100; unset until it is
	// scored.
	FitPct *int `json:"fitPct,omitempty"`
}

// draftedRefs names the posts the flow calls saved; names[i] is resps[i]'s
// platform.
func draftedRefs(resps []*draft_post.DraftPostResponse, names []string) []PostRef {
	var out []PostRef
	for i, r := range resps {
		if r == nil {
			continue
		}
		for _, p := range r.Posts {
			out = append(out, PostRef{ID: p.PostID, Title: cmp.Or(strings.TrimSpace(p.Title), "Untitled post"), Platform: names[i]})
		}
	}
	return out
}

// maxParallelDrafts caps how many platform drafts one draftPost call runs at
// once.
const maxParallelDrafts = 3

// forwardDraftEvents forwards the draft_post flow's events, namespaced, so
// drafts stream in live. The platform drafts run concurrently and the SSE
// writer behind onEvent is single-writer, so emits are serialised.
func forwardDraftEvents(onEvent OnEventFunc) draft_post.OnEventFunc {
	var mu sync.Mutex
	return func(name draft_post.SSEEventKind, data any) {
		mu.Lock()
		defer mu.Unlock()
		switch name {
		case draft_post.SSEEventStep:
			emit(onEvent, SSEEventDraftPostStep, data)
		case draft_post.SSEEventPost:
			emit(onEvent, SSEEventDraftPostPost, data)
		case draft_post.SSEEventWarning:
			emit(onEvent, SSEEventDraftPostWarning, data)
		}
	}
}

// draftCap is the most posts one draftPost call creates, across platforms.
func (st *requestState) draftCap() int {
	if st.maxDraftPosts <= 0 {
		return 5
	}
	return st.maxDraftPosts
}

// splitDraftBudget gives each of n platforms perPlatform drafts, in order,
// until the shared budget runs out; clamped reports whether any platform got
// fewer than perPlatform.
func splitDraftBudget(n, perPlatform, budget int) (counts []int, clamped bool) {
	counts = make([]int, n)
	for i := range counts {
		counts[i] = min(perPlatform, budget)
		if counts[i] < perPlatform {
			clamped = true
		}
		budget -= counts[i]
	}
	return counts, clamped
}

// snapshotDraft fills a draftPost call with the research and the steering it
// is made from, before its gate may hold it back: confirming the offer later
// drafts exactly that, not research discussed since or the "yes" message. A
// confirmed call already carries them.
func snapshotDraft(next ai.ToolFunc[DraftPostInput, assistantkit.Outcome[DraftPostOutput]]) ai.ToolFunc[DraftPostInput, assistantkit.Outcome[DraftPostOutput]] {
	return func(ctx *ai.ToolContext, in DraftPostInput) (assistantkit.Outcome[DraftPostOutput], error) {
		if !assistantkit.Confirmed(ctx) {
			st := getRequestState(ctx)
			source, err := resolveDraftSource(ctx, st, in.SourceMaterial)
			if err != nil {
				return assistantkit.Outcome[DraftPostOutput]{}, err
			}
			// No research is refused here, before any offer: one confirmed
			// later would draft from whatever was discussed since.
			if strings.TrimSpace(source.text) == "" {
				return assistantkit.Refuse[DraftPostOutput](noDraftSourceNote), nil
			}
			in.SourceMaterial, in.Cited, in.CitesKnown = source.text, source.cited, source.known
			in.Instruction = cmp.Or(in.Instruction, st.instruction)
		}
		return next(ctx, in)
	}
}

// resolveDraftSource returns the source text to draft from: an explicit override
// when given, else the most recent research answer in the conversation (CON-207
// FR2). The stored model message is the compact JSON envelope persistTurn writes
// (action + explanation), so the research lives in the "explanation" field —
// parse it rather than using the raw content. Only answers (action "answered" or
// empty, with no pack reporting an action) qualify, so an action-confirmation
// turn (e.g. a prior post_drafted) is never mistaken for research.
func resolveDraftSource(ctx context.Context, st *requestState, override string) (draftSource, error) {
	if s := strings.TrimSpace(override); s != "" {
		return draftSource{text: s}, nil
	}
	if st.repos.Messages == nil {
		return draftSource{}, nil
	}
	// The research is in the thread the turn is in; outside one, the
	// campaign's.
	scope, ok := assistant.Scope(ctx)
	if !ok {
		scope = viewcontext.Scope{Kind: models.AssistantScopeCampaign, ID: st.campaignID}
	}
	msgs, err := st.repos.Messages.ListRecent(ctx, scope.Kind, scope.ID, 10)
	if err != nil {
		return draftSource{}, fmt.Errorf("load conversation history: %w", err)
	}
	// Messages come back oldest-first; scan newest-first for the latest answer.
	for _, msg := range slices.Backward(msgs) {
		if msg.Role != "model" {
			continue
		}
		var env struct {
			Action      string `json:"action"`
			Explanation string `json:"explanation"`
			// Results is what each pack did; the turn's own action stays
			// "answered" when a tool did the work.
			Results map[string]json.RawMessage `json:"results"`
		}
		if err := json.Unmarshal([]byte(msg.Content), &env); err != nil {
			// Legacy/plain-text model message (not JSON-wrapped) — use it directly.
			if s := strings.TrimSpace(msg.Content); s != "" {
				return draftSource{text: s}, nil
			}
			continue
		}
		if !answeredOnly(env.Action, env.Results) {
			continue // an action confirmation, not research
		}
		if s := strings.TrimSpace(env.Explanation); s != "" {
			return draftSource{text: s, cited: assistantkit.Cited([]byte(msg.Content)), known: true}, nil
		}
	}
	return draftSource{}, nil
}

// draftSource is the research a draft is written from and the assets it
// quoted. known says whether those are known at all: pasted material and a
// plain-text answer say nothing of their sources, while a saved answer
// that quoted none came from general knowledge.
type draftSource struct {
	text  string
	cited []assistantkit.Source
	known bool
}

// answeredOnly reports whether a stored model turn only answered: neither
// it nor any pack's result names another action. A result that isn't an
// object names none.
func answeredOnly(action string, results map[string]json.RawMessage) bool {
	isAnswer := func(a string) bool { return a == "" || a == actionAnswered }
	if !isAnswer(action) {
		return false
	}
	for _, raw := range results {
		var r struct {
			Action string `json:"action"`
		}
		if json.Unmarshal(raw, &r) == nil && !isAnswer(r.Action) {
			return false
		}
	}
	return true
}

// tallyDrafts adds up what the platforms' draft flows wrote: a row per post,
// their publish dates and the flows' warnings. A platform that wrote nothing has a
// nil response.
func tallyDrafts(resps []*draft_post.DraftPostResponse, platformNames []string) (rows []DraftedRow, dates, warnings []string) {
	for i, resp := range resps {
		if resp == nil {
			continue
		}
		for _, p := range resp.Posts {
			rows = append(rows, DraftedRow{ID: p.PostID, Title: p.Title, PlatformID: p.PlatformID, Platform: platformNames[i], PostType: p.PostType, Date: p.PublishDate})
			if p.PublishDate != "" {
				dates = append(dates, p.PublishDate)
			}
		}
		warnings = append(warnings, resp.Warnings...)
	}
	return rows, dates, warnings
}

// softGenerateFailure turns a user-correctable generatePosts problem — a
// non-target platform, an unknown phase, or a past/invalid publish window — into
// a refusal the planner relays to the user, rather than a Go error. A Go error
// from a tool aborts the whole Generate turn; a refusal lets the assistant
// recover and suggest a valid alternative (e.g. today or a later date). It
// leaves generatedPostsResult unset, so run.go keeps the turn conversational
// ("answered") and the model's reply carries the suggestion.
func softGenerateFailure(err error) (assistantkit.Outcome[GeneratePostsOutput], error) {
	return assistantkit.Refuse[GeneratePostsOutput](err.Error()), nil
}

// softDraftFailure is the draftPost analogue of softGenerateFailure:
// a user-correctable problem (non-target platform, unknown phase, past/invalid
// date) becomes a refusal the planner relays, not a turn-aborting Go error. It leaves draftPostResult unset, so the turn stays conversational.
func softDraftFailure(err error) (assistantkit.Outcome[DraftPostOutput], error) {
	return assistantkit.Refuse[DraftPostOutput](err.Error()), nil
}

// resolveGenerateCount maps the model-supplied count to the number of posts the
// generatePosts tool will actually create. An explicit positive count is honored
// exactly. A missing or non-positive count defaults to 1 — the safe minimum, so
// a planner that omits count (as Haiku does for "generate 1 post") can never
// over-produce; the model is instead told to pass 3 for a vague "a few". Anything
// above the per-call cap (maxN, default 10) is clamped down. Returns the
// effective count, the requested count after the default is applied (surfaced as
// RequestedCount), and whether the request was clamped.
func resolveGenerateCount(requested, maxN int) (count, requestedOut int, clamped bool) {
	if maxN <= 0 {
		maxN = 10
	}
	if requested <= 0 {
		requested = 1
	}
	count = requested
	if count > maxN {
		count = maxN
		clamped = true
	}
	return count, requested, clamped
}

// singlePostWindowEnd collapses a derived date range to a single day when the
// tool is creating exactly one post and the user gave no explicit end. A lone
// post has nothing to spread across a window, so "generate 1 for Jul 22" must
// land on Jul 22 rather than the midpoint of resolveWindow's 14-day default. An
// explicit end (rawEnd != "") or a multi-post request keeps the resolved end.
func singlePostWindowEnd(resolvedStart, resolvedEnd, rawEnd string, count int) string {
	if count == 1 && rawEnd == "" {
		return resolvedStart
	}
	return resolvedEnd
}

// publishDatesOf extracts the actual publish dates of the created posts, so the
// model reports the real dates in its reply instead of inventing them.
func publishDatesOf(posts []content_plan.DraftPost) []string {
	out := make([]string, 0, len(posts))
	for _, p := range posts {
		if p.PublishDate != "" {
			out = append(out, p.PublishDate)
		}
	}
	return out
}

// minAskAssetsSimilarity is the cosine-similarity floor for asset Q&A. Lower
// than content_plan's generation threshold: a specific question benefits from
// recall, and the planner filters the returned excerpts.
const minAskAssetsSimilarity = 0.5

// askAssetsChunkLimit caps how many chunks the Q&A tool returns to the planner.
const askAssetsChunkLimit = 8

// toolAskCampaignAssets answers a question grounded in the campaign's attached
// assets by embedding the query and searching the assets' chunks. It
// is read-only and degrades cleanly (available:false / a note) rather than
// failing the turn when the embedder is unavailable or nothing matches.
func toolAskCampaignAssets(ctx context.Context, in AskCampaignAssetsInput) (*AskCampaignAssetsOutput, error) {
	st := getRequestState(ctx)
	query := strings.TrimSpace(in.Query)
	if query == "" {
		return nil, assistantkit.Refused("ask a question about the campaign's assets")
	}
	if !embedopts.Available(st.embedder) || st.repos.Chunks == nil || st.repos.Assets == nil {
		return &AskCampaignAssetsOutput{Available: false, Note: "asset search is unavailable right now"}, nil
	}

	ids, openOnly, note, err := askScope(ctx, st, in)
	if err != nil {
		return nil, err
	}
	if note != "" {
		return &AskCampaignAssetsOutput{Available: true, Note: note}, nil
	}

	qResp, err := st.embedder.Embed(ctx, &ai.EmbedRequest{
		Input:   []*ai.Document{ai.DocumentFromText(query, nil)},
		Options: embedopts.Query(),
	})
	if err != nil || len(qResp.Embeddings) == 0 {
		return &AskCampaignAssetsOutput{Available: false, Note: "asset search is unavailable right now"}, nil
	}

	chunks, err := st.repos.Chunks.SearchSimilar(ctx, pgvector.NewHalfVector(qResp.Embeddings[0].Embedding), ids, minAskAssetsSimilarity, askAssetsChunkLimit)
	if err != nil {
		return nil, fmt.Errorf("search assets: %w", err)
	}
	if len(chunks) == 0 {
		out := &AskCampaignAssetsOutput{Available: true, Note: "no attached asset content matched the question", OpenAssetOnly: openOnly}
		st.recordAsk(in, out)
		return out, nil
	}

	titles := make(map[string]string)
	if metas, err := st.repos.Assets.ListMeta(ctx, ids); err == nil {
		for _, a := range metas {
			titles[a.ID] = a.Title
		}
	}
	excerpts := make([]AssetExcerpt, 0, len(chunks))
	for _, c := range chunks {
		excerpts = append(excerpts, AssetExcerpt{
			AssetID: c.AssetID,
			Title:   titles[c.AssetID],
			Pages:   pageRef(c.PageStart, c.PageEnd),
			Text:    c.Content,
		})
	}
	out := &AskCampaignAssetsOutput{Excerpts: excerpts, Available: true, OpenAssetOnly: openOnly}
	st.recordAsk(in, out)
	return out, nil
}

// recordAsk keeps an answer's sources for the turn's result: what was
// searched, and the passages' assets and pages without their text.
func (st *requestState) recordAsk(in AskCampaignAssetsInput, out *AskCampaignAssetsOutput) {
	r := &AskResult{Scope: askScopeCampaign, Excerpts: make([]AskCite, len(out.Excerpts))}
	switch {
	case out.OpenAssetOnly:
		r.Scope = askScopeOpenAsset
	case len(in.AssetIDs) > 0:
		r.Scope = askScopeAsked
	}
	for i, e := range out.Excerpts {
		r.Excerpts[i] = AskCite{AssetID: e.AssetID, Title: e.Title, Pages: e.Pages}
	}
	st.mu.Lock()
	st.ask = r
	st.mu.Unlock()
}

// askScope is the ready assets a question searches: the ones asked for,
// else the asset open on screen unless all of them are asked for, else every
// ready asset of the campaign. openOnly reports the open asset alone; a note
// says why there is nothing to search.
func askScope(ctx context.Context, st *requestState, in AskCampaignAssetsInput) (ids []string, openOnly bool, note string, err error) {
	if ids, err = readyCampaignAssetIDs(ctx, st.campaign, st.repos.Assets); err != nil {
		return nil, false, "", fmt.Errorf("resolve campaign assets: %w", err)
	}
	if len(ids) == 0 {
		return nil, false, "this campaign has no ready assets to search", nil
	}
	if len(in.AssetIDs) > 0 {
		ids = slices.DeleteFunc(ids, func(id string) bool { return !slices.Contains(in.AssetIDs, id) })
		if len(ids) == 0 {
			return nil, false, "none of the selected assets are ready assets of this campaign; the campaign's other ready assets can be searched without the selection", nil
		}
		return ids, false, "", nil
	}
	if in.AllAssets {
		return ids, false, "", nil
	}
	open, unready, err := openAsset(ctx)
	switch {
	case err != nil:
		return nil, false, "", fmt.Errorf("resolve the open asset: %w", err)
	case unready:
		return nil, false, openAssetUnready, nil
	case open != "":
		return []string{open}, true, "", nil
	}
	return ids, false, "", nil
}

// openAssetUnready is the refusal for a call on the page of one of the
// campaign's assets that isn't ready to use.
const openAssetUnready = "the asset open on screen isn't ready to use yet; set allAssets to use the campaign's other assets, or wait until it's read in"

// onOpenAsset makes the asset open on the user's screen the default source
// of a generation, when it is one of the campaign's assets: a call that
// names no assets and doesn't ask for all of them draws on it alone, and is
// refused while it isn't ready rather than widened to the others. It runs
// before the gate, so a proposal stores the source it will use and keeps it
// when confirmed from another screen.
func onOpenAsset[In, Out any](sources func(*In) (ids *[]string, all bool), next ai.ToolFunc[In, assistantkit.Outcome[Out]]) ai.ToolFunc[In, assistantkit.Outcome[Out]] {
	return func(ctx *ai.ToolContext, in In) (assistantkit.Outcome[Out], error) {
		if ids, all := sources(&in); !all && len(*ids) == 0 && !assistantkit.Confirmed(ctx) {
			open, unready, err := openAsset(ctx)
			if err != nil {
				return assistantkit.Outcome[Out]{}, err
			}
			if unready {
				return assistantkit.Refuse[Out](openAssetUnready), nil
			}
			if open != "" {
				*ids = []string{open}
			}
		}
		return next(ctx, in)
	}
}

// openAsset is the asset open on the user's screen when it is one of the
// campaign's ready assets. unready reports one of the campaign's assets that
// isn't ready; both are zero on any other screen, or for an asset outside
// the campaign.
func openAsset(ctx context.Context) (open string, unready bool, err error) {
	open = assistant.FocusedAsset(ctx)
	if open == "" {
		return "", false, nil
	}
	st := getRequestState(ctx)
	if st.repos.Assets == nil {
		return "", false, nil
	}
	ids, err := readyCampaignAssetIDs(ctx, st.campaign, st.repos.Assets)
	if err != nil {
		return "", false, err
	}
	switch {
	case slices.Contains(ids, open):
		return open, false, nil
	// A campaign with no list draws on every asset of the workspace.
	case len(st.campaign.AssetIDs) == 0 || slices.Contains(st.campaign.AssetIDs, open):
		return "", true, nil
	}
	return "", false, nil
}

// readyCampaignAssetIDs resolves the campaign's attached, ready asset IDs — the
// explicit AssetIDs list when set, otherwise all tenant-ready assets — excluding
// failed/partial — the same resolution content_plan uses. It does
// NOT require campaign.UseAssets: that flag governs automatic inclusion during
// generation, whereas Q&A is an explicit request to consult the assets.
func readyCampaignAssetIDs(ctx context.Context, campaign *models.Campaign, assets repository.AssetRepository) ([]string, error) {
	ready, _, err := flowkit.ReadyCampaignAssetIDs(ctx, assets, campaign)
	return ready, err
}

// ensureCampaignAssetUse turns on asset-sourced content generation when the
// campaign has ready attached assets but UseAssets is still off, and persists
// the flag so it sticks for later turns and the UI. content_plan
// injects the attached assets into the generation prompt whenever UseAssets is
// true, so flipping it here is all that's needed. Best-effort: if the flag
// can't be persisted, generation just proceeds without assets, as before.
func ensureCampaignAssetUse(ctx context.Context, st *requestState) {
	if st.campaign.UseAssets || st.repos.Assets == nil || st.repos.Campaigns == nil {
		return
	}
	if len(st.campaign.AssetIDs) == 0 {
		return // no assets attached to this campaign
	}
	ids, err := readyCampaignAssetIDs(ctx, st.campaign, st.repos.Assets)
	if err != nil || len(ids) == 0 {
		return // nothing ready to use
	}
	st.campaign.UseAssets = true
	if err := st.repos.Campaigns.Update(ctx, st.campaign); err != nil {
		st.campaign.UseAssets = false // keep in-memory state consistent with the DB
		slog.WarnContext(ctx, "could not enable asset use for generation",
			logging.AttrComponent, "genkit.campaign_assistant",
			"campaign_id", st.campaignID, logging.AttrError, err)
	}
}

// pageRef renders an asset chunk's page span for citation.
func pageRef(start, end *int) string {
	if start == nil {
		return ""
	}
	if end == nil || *end == *start {
		return fmt.Sprintf("p. %d", *start)
	}
	return fmt.Sprintf("pp. %d-%d", *start, *end)
}

// resolveTargetPlatforms maps requested platform names/ids to campaign-target
// platform ids. It errors (naming the targets) when a requested platform isn't
// one the campaign already targets — no silent scope expansion.
func resolveTargetPlatforms(campaign *models.Campaign, requested []string) (ids, names []string, err error) {
	if len(requested) == 0 {
		return nil, nil, fmt.Errorf("say which platform to add posts for")
	}
	byID := make(map[string]models.Platform, len(campaign.Platforms))
	byName := make(map[string]models.Platform, len(campaign.Platforms))
	targetNames := make([]string, 0, len(campaign.Platforms))
	for _, p := range campaign.Platforms {
		byID[p.ID] = p
		byName[strings.ToLower(p.Name)] = p
		targetNames = append(targetNames, p.Name)
	}
	seen := make(map[string]bool)
	for _, r := range requested {
		p, ok := byID[r]
		if !ok {
			p, ok = byName[strings.ToLower(strings.TrimSpace(r))]
		}
		if !ok {
			return nil, nil, fmt.Errorf("%q is not one of this campaign's target platforms (%s) — add it to the campaign first, or pick a targeted one", r, strings.Join(targetNames, ", "))
		}
		if seen[p.ID] {
			continue
		}
		seen[p.ID] = true
		ids = append(ids, p.ID)
		names = append(names, p.Name)
	}
	return ids, names, nil
}

func campaignPhases(campaign *models.Campaign) []models.CampaignTypePhase {
	if campaign.CampaignType == nil {
		return nil
	}
	return campaign.CampaignType.Phases
}

// resolvePhase resolves "current"/empty to the timeline-current phase; otherwise
// matches by id or name.
func resolvePhase(campaign *models.Campaign, phase string, today time.Time) (id, name string, err error) {
	phases := campaignPhases(campaign)
	if len(phases) == 0 {
		return "", "", fmt.Errorf("this campaign's type has no phases")
	}
	p := strings.TrimSpace(phase)
	if p == "" || strings.EqualFold(p, "current") {
		cur := currentPhase(campaign, today)
		return cur.ID, cur.Name, nil
	}
	for _, ph := range phases {
		if ph.ID == p || strings.EqualFold(ph.Name, p) {
			return ph.ID, ph.Name, nil
		}
	}
	pnames := make([]string, 0, len(phases))
	for _, ph := range phases {
		pnames = append(pnames, ph.Name)
	}
	return "", "", fmt.Errorf("unknown phase %q; the campaign's phases are: %s", phase, strings.Join(pnames, ", "))
}

// currentPhase returns the phase whose window contains today — the campaign's
// effective phase plan (its manual plan when set, else the even split
// of [StartDate, EndDate]). Before the campaign starts it's the first phase,
// after it ends the last; an undated campaign falls back to the first phase.
// Callers guarantee the type has phases.
func currentPhase(campaign *models.Campaign, today time.Time) models.CampaignTypePhase {
	ph, _ := campaignphase.PhaseAt(campaign, today)
	return ph
}

// resolveWindow validates the model-resolved publish window and fills in a
// missing bound rather than failing: the planner often resolves only one side
// of a vague timeframe ("upcoming weeks" → a start, no end). A non-empty but
// malformed bound is still rejected. It defaults to a 14-day span and clamps a
// past start to today so drafts are never dated in the past.
func resolveWindow(startStr, endStr string, today time.Time) (string, string, error) {
	const iso = "2006-01-02"
	const spanDays = 14
	todayDate, _ := time.Parse(iso, today.Format(iso))
	startStr, endStr = strings.TrimSpace(startStr), strings.TrimSpace(endStr)

	var s, e time.Time
	haveStart, haveEnd := startStr != "", endStr != ""
	if haveStart {
		t, err := time.Parse(iso, startStr)
		if err != nil {
			return "", "", fmt.Errorf("windowStart must be an ISO date (YYYY-MM-DD)")
		}
		s = t
	}
	if haveEnd {
		t, err := time.Parse(iso, endStr)
		if err != nil {
			return "", "", fmt.Errorf("windowEnd must be an ISO date (YYYY-MM-DD)")
		}
		e = t
	}

	// Derive whichever bound the model left out.
	switch {
	case !haveStart && !haveEnd:
		s, e = todayDate, todayDate.AddDate(0, 0, spanDays)
	case haveStart && !haveEnd:
		e = s.AddDate(0, 0, spanDays)
	case !haveStart && haveEnd:
		s = todayDate
	}

	if e.Before(s) {
		return "", "", fmt.Errorf("the timeframe's end is before its start")
	}
	// Reject an explicitly-requested past date rather than silently clamping it
	// to today. Derived bounds default to today, so only a user-supplied
	// start/end can be in the past here; the planner is told to catch this first
	// and reply conversationally, and this is the backstop.
	if haveStart && s.Before(todayDate) {
		return "", "", fmt.Errorf("%s is in the past — choose %s (today) or a later date", startStr, todayDate.Format(iso))
	}
	if haveEnd && e.Before(todayDate) {
		return "", "", fmt.Errorf("%s is in the past — choose %s (today) or a later date", endStr, todayDate.Format(iso))
	}
	return s.Format(iso), e.Format(iso), nil
}

func toolSetCampaignDates(ctx context.Context, in SetCampaignDatesInput) (*SetCampaignDatesOutput, error) {
	st := getRequestState(ctx)
	c := st.campaign
	start, end, err := newCampaignDates(c, in)
	if err != nil {
		return nil, err
	}

	// Count eligible (draft/ready) posts that will fall outside the new range.
	// Load before persisting the date change so a lookup failure aborts cleanly
	// instead of saving the dates and silently reporting zero out-of-range posts.
	posts, err := st.repos.Posts.ListByCampaign(ctx, st.campaignID)
	if err != nil {
		return nil, fmt.Errorf("list posts: %w", err)
	}
	outside := postsOutside(posts, start, end)

	// The dates are written only if they are still the ones this turn read,
	// so the logged before is what the change replaced.
	before := assistantundo.CampaignDates(c)
	ok, err := st.repos.Campaigns.SetDates(ctx, st.campaignID, c.StartDate, c.EndDate, start, end)
	if err != nil {
		return nil, fmt.Errorf("update campaign dates: %w", err)
	}
	if !ok {
		return nil, assistantkit.Refused("the campaign's dates were changed while I was working on this, so I left them as they are; check them and ask again if you still want the change")
	}
	_, source := campaignphase.Resolve(c)
	c.StartDate = start
	c.EndDate = end
	c.UpdatedAt = time.Now().UTC()
	if source == campaignphase.SourceManual {
		reboundPhasePlan(ctx, st, c)
	}

	startStr, endStr := isoDate(start), isoDate(end)
	st.datesResult = &DatesResult{StartDate: startStr, EndDate: endStr, PostsOutsideRange: outside,
		UndoID: st.logChange(ctx, models.AssistantActionCampaignDates, before, assistantundo.CampaignDates(c))}
	st.recordWrite(actionDatesUpdated)
	out := &SetCampaignDatesOutput{StartDate: startStr, EndDate: endStr, PostsOutsideRange: outside}
	if campaignphase.NeedsEndDate(c) {
		out.Note = "saved with no end date, but " + campaignphase.EndDateRequiredMsg
	}
	return out, nil
}

// newCampaignDates is the campaign's dates with the tool's changes applied:
// a new start, a new end, or the end cleared. A campaign keeps a start
// date; an end date, when it has one, is at least a day after it.
func newCampaignDates(c *models.Campaign, in SetCampaignDatesInput) (start, end *time.Time, err error) {
	startStr, endStr := strings.TrimSpace(in.StartDate), strings.TrimSpace(in.EndDate)
	switch {
	case startStr == "" && endStr == "" && !in.ClearEndDate:
		return nil, nil, assistantkit.Refused("give a new start or end date, or clear the end date")
	case endStr != "" && in.ClearEndDate:
		return nil, nil, assistantkit.Refused("give a new end date or clear it, not both")
	}
	start, end = c.StartDate, c.EndDate
	if startStr != "" {
		t, perr := time.Parse(time.DateOnly, startStr)
		if perr != nil {
			return nil, nil, assistantkit.Refused("startDate must be an ISO date (YYYY-MM-DD)")
		}
		start = &t
	}
	if endStr != "" {
		t, perr := time.Parse(time.DateOnly, endStr)
		if perr != nil {
			return nil, nil, assistantkit.Refused("endDate must be an ISO date (YYYY-MM-DD)")
		}
		end = &t
	}
	if in.ClearEndDate {
		end = nil
	}
	if start == nil {
		return nil, nil, assistantkit.Refused("the campaign needs a start date — please provide one")
	}
	if end == nil {
		return start, nil, nil
	}
	if !start.Before(*end) {
		return nil, nil, assistantkit.Refused("the start date must be before the end date")
	}
	if end.Sub(*start) < 24*time.Hour {
		return nil, nil, assistantkit.Refused("the campaign must span at least one day")
	}
	return start, end, nil
}

// postsOutside counts the eligible (draft/ready) posts dated outside
// [start, end], or before start when there is no end.
func postsOutside(posts []models.Post, start, end *time.Time) int {
	lo := dateOnly(*start)
	outside := 0
	for _, p := range posts {
		if !reschedule.Eligible(p.Status) || p.ScheduledAt == nil {
			continue
		}
		d := dateOnly(*p.ScheduledAt)
		if d.Before(lo) || end != nil && d.After(dateOnly(*end)) {
			outside++
		}
	}
	return outside
}

// isoDate is t as YYYY-MM-DD, empty when nil.
func isoDate(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

// reboundPhasePlan re-anchors the campaign's manual phase plan to its new
// dates, as a date edit does, so later reads keep its inner boundaries. A
// plan that no longer fits is left stored, so undoing the dates can bring it
// back; until then the phases are derived from the dates.
func reboundPhasePlan(ctx context.Context, st *requestState, c *models.Campaign) {
	entries, ok := campaignphase.Rebound(c, c.PhaseWindows)
	if !ok {
		return
	}
	rows := make([]models.CampaignPhaseWindow, len(entries))
	for i, e := range entries {
		rows[i] = models.CampaignPhaseWindow{PhaseID: e.PhaseID, StartDate: e.Start, EndDate: e.End}
	}
	if err := st.repos.Campaigns.ReplacePhaseWindows(ctx, c.ID, rows); err != nil {
		slog.WarnContext(ctx, "re-anchoring campaign phase plan failed", logging.AttrComponent, logComponent, "campaign_id", c.ID, logging.AttrError, err)
		return
	}
	c.PhaseWindows = rows
}

// checkCampaignDated refuses redistribution until the campaign has a
// timeline to spread posts across: a start date, and an end date when its
// type has more than one phase.
func checkCampaignDated(c *models.Campaign) error {
	if c.StartDate == nil {
		return assistantkit.Refused("set the campaign's start date first, then I can redistribute the posts")
	}
	if campaignphase.NeedsEndDate(c) {
		return assistantkit.Refused(campaignphase.EndDateRequiredMsg)
	}
	return nil
}

func toolRedistributePosts(ctx context.Context) (*RedistributePostsOutput, error) {
	st := getRequestState(ctx)
	c := st.campaign
	if err := checkCampaignDated(c); err != nil {
		return nil, err
	}

	posts, err := st.repos.Posts.ListByCampaign(ctx, st.campaignID)
	if err != nil {
		return nil, fmt.Errorf("list posts: %w", err)
	}

	batch, phaseOf := redistributeMoves(c, posts, time.Now())
	moved := []string{}
	if len(batch) > 0 {
		// The write re-checks each post's schedule, so a post edited since
		// the list keeps the user's change.
		if moved, err = st.repos.Posts.MoveScheduledAt(ctx, batch, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("persist redistributed posts: %w", err)
		}
	}
	phasesTouched := make(map[string]bool)
	for _, id := range moved {
		phasesTouched[phaseOf[id]] = true
	}

	st.redistributeResult = &RedistributeResult{PostsUpdated: len(moved), PhaseCount: len(phasesTouched)}
	st.recordWrite(actionPostsRedistributed)
	return &RedistributePostsOutput{PostsUpdated: len(moved), PhaseCount: len(phasesTouched)}, nil
}

// redistributeMoves is the redistribution plan as schedule moves: each post
// lands on its planned date at the campaign's publishing time in its
// timezone, a minute later per post already holding that instant. phaseOf
// maps each moving post to its phase id ("" for none).
func redistributeMoves(c *models.Campaign, posts []models.Post, now time.Time) ([]repository.ScheduleMove, map[string]string) {
	loc := calendarcheck.Location(c)
	byID := make(map[string]*models.Post, len(posts))
	for i := range posts {
		byID[posts[i].ID] = &posts[i]
	}
	type target struct {
		p    *models.Post
		date string
	}
	var targets []target
	moving := map[string]bool{}
	for _, a := range reschedule.Plan(c, posts, campaigngoal.Today(now, loc)) {
		p := byID[a.PostID]
		date := a.ScheduledAt.Format(time.DateOnly)
		if p == nil || p.ScheduledAt != nil && p.ScheduledAt.In(loc).Format(time.DateOnly) == date {
			continue // already on the target date
		}
		targets = append(targets, target{p, date})
		moving[p.ID] = true
	}
	taken := map[time.Time]bool{}
	for _, p := range posts {
		if p.ScheduledAt != nil && !moving[p.ID] {
			taken[p.ScheduledAt.UTC()] = true
		}
	}
	var batch []repository.ScheduleMove
	phaseOf := map[string]string{}
	for _, t := range targets {
		at, _, _ := scheduling.ComposeScheduledAt(t.date, t.p.ID, loc,
			c.PublishingTime, c.PublishingDays, c.SpreadMinutes, c.StartDate, c.EndDate)
		if at == nil {
			continue
		}
		to := freeInstant(at.UTC(), taken)
		taken[to] = true
		batch = append(batch, repository.ScheduleMove{PostID: t.p.ID, From: t.p.ScheduledAt, To: to})
		phaseOf[t.p.ID] = ""
		if t.p.CampaignTypePhaseID != nil {
			phaseOf[t.p.ID] = *t.p.CampaignTypePhaseID
		}
	}
	return batch, phaseOf
}

// maxSameTimeNudge bounds how far freeInstant moves a post off a taken
// instant.
const maxSameTimeNudge = 60

// freeInstant is at, or the first minute after it no other post holds; at
// itself once maxSameTimeNudge minutes are all taken.
func freeInstant(at time.Time, taken map[time.Time]bool) time.Time {
	for i := range maxSameTimeNudge {
		if t := at.Add(time.Duration(i) * time.Minute); !taken[t] {
			return t
		}
	}
	return at
}

// dateOnly truncates a time to its calendar date at 00:00 UTC.
func dateOnly(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}

// toolCheckBrief reviews the brief and offers each open finding its fix,
// as reviewCampaign does, so the card's rows carry keys, fixes and IGNORE.
func toolCheckBrief(ctx context.Context) (*ReviewOutput, error) {
	st := getRequestState(ctx)
	out := NewReview(st.campaignID)
	if !st.reserveHeavy(ctx) {
		out.Note = heavySkipNote
		return out, nil
	}
	if st.checkBrief == nil {
		return nil, fmt.Errorf("brief review is not available")
	}
	emit(st.onEvent, SSEEventCheckBriefStarted, struct{}{})
	nested := consistency.OnEventFunc(func(_ consistency.SSEEventKind, _ any) {}) // step events not surfaced individually
	review, err := st.checkBrief(ctx, st.campaignID, nested)
	if err != nil {
		return nil, err
	}
	dismissed, err := DismissedKeys(ctx, st.repos.Dismissals, st.campaignID)
	if err != nil {
		return nil, err
	}
	if err := out.AddBrief(ctx, review, dismissed, reviewOffers()); err != nil {
		return nil, err
	}
	st.briefReviewResult, st.briefReviewOut = review, out
	return out, nil
}

// toolCheckPostsConsistency reviews the posts against the brief and offers
// each drifting post its fixes, as reviewCampaign does.
func toolCheckPostsConsistency(ctx context.Context, in CheckPostsInput) (*ReviewOutput, error) {
	st := getRequestState(ctx)
	out := NewReview(st.campaignID)
	if !st.reserveHeavy(ctx) {
		out.Note = heavySkipNote
		return out, nil
	}
	if st.checkPosts == nil {
		return nil, fmt.Errorf("posts review is not available")
	}
	emit(st.onEvent, SSEEventCheckPostsStarted, struct{}{})
	nested := consistency.OnEventFunc(func(_ consistency.SSEEventKind, _ any) {})
	review, err := st.checkPosts(ctx, consistency.PostsCheckRequest{CampaignID: st.campaignID, Max: in.Max}, nested)
	if err != nil {
		return nil, err
	}
	dismissed, err := DismissedKeys(ctx, st.repos.Dismissals, st.campaignID)
	if err != nil {
		return nil, err
	}
	if err := out.AddPosts(ctx, review, dismissed, reviewOffers()); err != nil {
		return nil, err
	}
	st.postsReviewResult, st.postsReviewOut = review, out
	return out, nil
}

// reviewOffers are the fixes this pack's reviews offer: the brief through
// its own enrichBrief, a post through the repair pack's revisePost when
// that is registered.
func reviewOffers() ReviewOffers {
	return ReviewOffers{Brief: true, Revise: assistantkit.IsGated("revisePost")}
}
