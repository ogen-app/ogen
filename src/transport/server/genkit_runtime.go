package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/firebase/genkit/go/ai"
	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/anthropic"
	"go.opentelemetry.io/otel/attribute"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/asset_analysis"
	"github.com/ogen-app/ogen/src/genkit/flows/asset_compare"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant/packs"
	"github.com/ogen-app/ogen/src/genkit/flows/brand_check"
	"github.com/ogen-app/ogen/src/genkit/flows/brand_distill"
	"github.com/ogen-app/ogen/src/genkit/flows/campaign_assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/consistency"
	"github.com/ogen-app/ogen/src/genkit/flows/content_plan"
	"github.com/ogen-app/ogen/src/genkit/flows/draft_post"
	"github.com/ogen-app/ogen/src/genkit/flows/enrich_brief"
	"github.com/ogen-app/ogen/src/genkit/flows/ideas_common"
	"github.com/ogen-app/ogen/src/genkit/flows/more_like_these"
	"github.com/ogen-app/ogen/src/genkit/flows/post_assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/post_quality"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/secrets"
	"github.com/ogen-app/ogen/src/infra/vendors/llm"
	"github.com/ogen-app/ogen/src/kernel/config"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/telemetry"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/overview"
	"github.com/ogen-app/ogen/src/usecase/notes"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/restore"
	"github.com/ogen-app/ogen/src/usecase/post_actions/schedule"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/qualityauto"
)

// ErrAnthropicUnavailable is returned by the runtime callbacks when no
// Anthropic key is currently configured. Handlers map this to 503 via
// IsAnthropicAvailable, so the SSE stream is never opened in the
// unavailable case.
var ErrAnthropicUnavailable = errors.New("anthropic api key not configured")

// genkitRuntime owns a *genkit.Genkit dedicated to the Anthropic flows.
// The plugin captures its API key at genkit.Init time, so changing the
// key requires re-initialising the whole instance — Rebuild does that
// under a write lock and atomically swaps the cached callbacks.
//
// The embedding genkit instance lives separately (deps.initIngestion): it is
// built once at boot, never rebuilt, and shared with the runtime via
// the embedder dependency. Splitting the two instances keeps the
// Anthropic rebuild from disturbing the embedder bound to the
// embedding instance.
type genkitRuntime struct {
	mu sync.RWMutex

	g      *genkit.Genkit
	plugin *anthropic.Anthropic

	contentPlanFn     func(ctx context.Context, req content_plan.ContentPlanRequest, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error)
	postQualityFns    postQualityFns
	enrichBriefFn     func(ctx context.Context, req enrich_brief.EnrichBriefRequest, onEvent enrich_brief.OnEventFunc) (*enrich_brief.EnrichBriefResponse, error)
	assistantFn       assistant.Runner
	answerAssistantFn func(ctx context.Context, req assistant.AnswerRequest, onEvent assistant.OnEventFunc) (*assistant.Response, error)
	sourceReadyFn     func(ctx context.Context, campaignID, title string) error
	generatePostsFn   func(ctx context.Context, req content_plan.GeneratePostsRequest, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error)
	draftPostFn       func(ctx context.Context, req draft_post.DraftPostRequest, onEvent draft_post.OnEventFunc) (*draft_post.DraftPostResponse, error)
	checkBriefFn      func(ctx context.Context, campaignID string, onEvent consistency.OnEventFunc) (*consistency.BriefReview, error)
	checkPostsFn      func(ctx context.Context, req consistency.PostsCheckRequest, onEvent consistency.OnEventFunc) (*consistency.PostsReview, error)
	analyzeAssetFn    func(ctx context.Context, req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error)
	distillIdeasFn    func(ctx context.Context, req asset_analysis.DistillRequest) (*asset_analysis.DistillResponse, error)
	reviseFn          post_assistant.Reviser
	adaptFn           post_assistant.Adapter
	carryFn           post_assistant.Carrier
	brandDistill      brand_distill.Callbacks

	cfg                 *config.Config
	hub                 eventhub.Hub
	embedder            ai.Embedder
	contentPlanRepos    content_plan.ContentPlanRepos
	postAssistRepos     post_assistant.PostAssistantRepos
	postQualityRepos    post_quality.PostQualityRepos
	enrichBriefRepos    enrich_brief.EnrichBriefRepos
	campaignAssistRepos campaign_assistant.CampaignAssistantRepos
	assistantRepos      assistant.Repos
	packDeps            packs.Deps
	draftPostRepos      draft_post.DraftPostRepos
	campaignOverviewSvc *overview.Service
	cloneSvc            *clone.Service
	threadSplitSvc      *threadsplit.Service
	restoreSvc          *restore.Service
	scheduleSvc         *schedule.Service
	noteSvc             *notes.Service
	postSets            postSets
	recorder            *usage.Recorder
	checker             *usage.Checker
	notifier            *notify.Service
	limiter             *entitlements.Limiter
	qualityAuto         *qualityauto.Service
}

// postSets are what the post pack works across a post's platforms with:
// adapting it, carrying its edits over, its figures everywhere, and the
// workspace's profile, whose connected accounts it adapts for.
type postSets struct {
	adapt      post_assistant.Adapting
	drift      post_assistant.CarryingOver
	pieceStats post_assistant.PieceStatsReader
	profileID  func(context.Context) (string, error)
}

// genkitDeps groups the runtime's static inputs: things captured at
// boot and reused on every rebuild.
type genkitDeps struct {
	cfg                 *config.Config
	hub                 eventhub.Hub
	embedder            ai.Embedder
	contentPlanRepos    content_plan.ContentPlanRepos
	postAssistRepos     post_assistant.PostAssistantRepos
	postQualityRepos    post_quality.PostQualityRepos
	enrichBriefRepos    enrich_brief.EnrichBriefRepos
	campaignAssistRepos campaign_assistant.CampaignAssistantRepos
	assistantRepos      assistant.Repos
	packDeps            packs.Deps
	draftPostRepos      draft_post.DraftPostRepos
	campaignOverviewSvc *overview.Service
	cloneSvc            *clone.Service
	threadSplitSvc      *threadsplit.Service
	restoreSvc          *restore.Service
	scheduleSvc         *schedule.Service
	noteSvc             *notes.Service
	postSets            postSets
	recorder            *usage.Recorder
	checker             *usage.Checker
	notifier            *notify.Service
	limiter             *entitlements.Limiter
	qualityAuto         *qualityauto.Service
}

// newGenkitRuntime builds the runtime and runs the initial rebuild.
// The boot path is allowed to start without an Anthropic key — the
// runtime's callbacks then return ErrAnthropicUnavailable until a key
// is added via the secrets API. Any error from the rebuild path
// (e.g. flow registration on a valid key) is returned so the caller
// can decide whether to fail boot.
func newGenkitRuntime(ctx context.Context, deps genkitDeps, store secrets.Store) (*genkitRuntime, error) {
	r := &genkitRuntime{
		cfg:                 deps.cfg,
		hub:                 deps.hub,
		embedder:            deps.embedder,
		contentPlanRepos:    deps.contentPlanRepos,
		postAssistRepos:     deps.postAssistRepos,
		postQualityRepos:    deps.postQualityRepos,
		enrichBriefRepos:    deps.enrichBriefRepos,
		campaignAssistRepos: deps.campaignAssistRepos,
		assistantRepos:      deps.assistantRepos,
		packDeps:            deps.packDeps,
		draftPostRepos:      deps.draftPostRepos,
		campaignOverviewSvc: deps.campaignOverviewSvc,
		cloneSvc:            deps.cloneSvc,
		threadSplitSvc:      deps.threadSplitSvc,
		restoreSvc:          deps.restoreSvc,
		scheduleSvc:         deps.scheduleSvc,
		noteSvc:             deps.noteSvc,
		postSets:            deps.postSets,
		limiter:             deps.limiter,
		qualityAuto:         deps.qualityAuto,
		recorder:            deps.recorder,
		checker:             deps.checker,
		notifier:            deps.notifier,
	}

	// CON-112 fix: stabilize the outgoing tool order so Anthropic's strict-tool
	// grammar-compilation cache stays warm across requests. Must be installed
	// before the plugin builds its client (from http.DefaultTransport), and
	// before the debug-logging wrap below so logging measures the stabilized
	// request. On by default; opt out via ANTHROPIC_STABLE_TOOL_ORDER=false.
	//
	// It also places the prompt-cache breakpoints for calls that ask for them
	// (llm.CachePrompt: the assistants' tool loops), whatever model the slot
	// resolves to. See InstallAnthropicToolOrderStabilizer.
	if r.cfg == nil || r.cfg.AnthropicStableToolOrder {
		InstallAnthropicToolOrderStabilizer()
	}

	// Opt-in Anthropic HTTP tracing (CON-112 perf diagnostics) — must be
	// installed before the plugin builds its client so the wrapped transport is
	// in place.
	if r.cfg != nil && r.cfg.AnthropicDebugHTTP {
		InstallAnthropicHTTPLogging()
	}

	if err := r.rebuild(ctx, store); err != nil {
		return nil, err
	}

	store.Subscribe(secrets.NameAnthropicAPIKey, func() {
		if err := r.rebuild(context.Background(), store); err != nil {
			slog.Error("rebuild after anthropic_api_key change failed",
				logging.AttrComponent, "genkit",
				logging.AttrError, err)
			// A failed rebuild silently disables all AI flows until the
			// next key change — surface it to Sentry, not just the logs.
			telemetry.CaptureError(context.Background(), err,
				attribute.String("component", "genkit"),
				attribute.String("cause", "anthropic_key_rebuild"))
		}
	})
	return r, nil
}

// IsAnthropicAvailable reports whether the runtime currently has live
// Anthropic-backed flows. Handlers consult this before opening SSE
// streams so a missing key produces a clean 503.
func (r *genkitRuntime) IsAnthropicAvailable() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.contentPlanFn != nil && r.assistantFn != nil && r.postQualityFns.assess != nil && r.enrichBriefFn != nil && r.checkBriefFn != nil && r.checkPostsFn != nil
}

func (r *genkitRuntime) GenerateDraft(ctx context.Context, campaignID string, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error) {
	r.mu.RLock()
	fn := r.contentPlanFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, content_plan.ContentPlanRequest{CampaignID: campaignID}, onEvent)
}

func (r *genkitRuntime) AssessPostQuality(ctx context.Context, postID string, onEvent post_quality.OnEventFunc) (*post_quality.PostQualityResponse, error) {
	r.mu.RLock()
	fn := r.postQualityFns.assess
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, postID, onEvent)
}

// RevisePost rewrites one post by an instruction through the post
// assistant's writer and saves the result as a version. It is a paid model
// call outside the assistant, so it checks the workspace's spend cap itself;
// a reached cap is a *usage.LimitExceededError.
func (r *genkitRuntime) RevisePost(ctx context.Context, postID, instruction, note string) (*post_assistant.Revision, error) {
	r.mu.RLock()
	fn := r.reviseFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	if err := r.checker.Enforce(ctx); err != nil {
		return nil, err
	}
	return fn(ctx, postID, instruction, note)
}

// AdaptCopy writes a post's copy for another platform through the post
// assistant's writer, saving nothing. It is a paid model call outside the
// assistant, so it checks the workspace's spend cap itself before each call;
// a reached cap is a *usage.LimitExceededError.
func (r *genkitRuntime) AdaptCopy(ctx context.Context, postID, platformID, postType string) (string, string, error) {
	r.mu.RLock()
	fn := r.adaptFn
	r.mu.RUnlock()
	if fn == nil {
		return "", "", fmt.Errorf("%w: %w", adapt.ErrWriterUnavailable, ErrAnthropicUnavailable)
	}
	if err := r.checker.Enforce(ctx); err != nil {
		return "", "", err
	}
	return fn(ctx, postID, platformID, postType)
}

// CanAdapt reports whether AdaptCopy has a writer.
func (r *genkitRuntime) CanAdapt() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.adaptFn != nil
}

// CarryOver writes an original's change into an adaptation through the post
// assistant's writer, saving nothing, after checking the spend cap.
func (r *genkitRuntime) CarryOver(ctx context.Context, postID string, changes []textdiff.Change) (string, error) {
	r.mu.RLock()
	fn := r.carryFn
	r.mu.RUnlock()
	if fn == nil {
		return "", fmt.Errorf("%w: %w", drift.ErrCarrierUnavailable, ErrAnthropicUnavailable)
	}
	if err := r.checker.Enforce(ctx); err != nil {
		return "", err
	}
	return fn(ctx, postID, changes)
}

// EnforceSpend checks the workspace's spend cap for a paid call outside the
// assistant.
func (r *genkitRuntime) EnforceSpend(ctx context.Context) error {
	return r.checker.Enforce(ctx)
}

// PostQualityStatus returns a post's stored assessment and whether it is
// stale.
func (r *genkitRuntime) PostQualityStatus(ctx context.Context, postID string) (*post_quality.Status, error) {
	r.mu.RLock()
	fn := r.postQualityFns.status
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, postID)
}

// AutoAssessPost runs an automatic assessment for a lifecycle checkpoint.
func (r *genkitRuntime) AutoAssessPost(ctx context.Context, postID string, trigger models.QualityTrigger) (*post_quality.PostQualityResponse, error) {
	r.mu.RLock()
	fn := r.postQualityFns.auto
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, postID, trigger)
}

func (r *genkitRuntime) EnrichBrief(ctx context.Context, req enrich_brief.EnrichBriefRequest, onEvent enrich_brief.OnEventFunc) (*enrich_brief.EnrichBriefResponse, error) {
	r.mu.RLock()
	fn := r.enrichBriefFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

// DraftPost writes finished posts from source material and saves them as
// drafts.
func (r *genkitRuntime) DraftPost(ctx context.Context, req draft_post.DraftPostRequest, onEvent draft_post.OnEventFunc) (*draft_post.DraftPostResponse, error) {
	r.mu.RLock()
	fn := r.draftPostFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

// RunAssistant runs one universal assistant turn.
func (r *genkitRuntime) RunAssistant(ctx context.Context, req assistant.Request, onEvent assistant.OnEventFunc) (*assistant.Response, error) {
	r.mu.RLock()
	fn := r.assistantFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

// CampaignState reads what the campaign assistant knows of a campaign before
// it is asked: no model call, so it needs no provider.
func (r *genkitRuntime) CampaignState(ctx context.Context, campaignID string) (*campaign_assistant.CampaignState, error) {
	return campaign_assistant.ReadState(ctx, r.campaignAssistRepos, campaignID, time.Now().UTC())
}

// AnswerProposal confirms or dismisses an assistant offer from its card,
// without a model call.
func (r *genkitRuntime) AnswerProposal(ctx context.Context, req assistant.AnswerRequest, onEvent assistant.OnEventFunc) (*assistant.Response, error) {
	r.mu.RLock()
	fn := r.answerAssistantFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

// SourceReady offers again, in a campaign's thread, the requests that
// waited for a source, now that the one named title is ready. Without the
// assistant it does nothing.
func (r *genkitRuntime) SourceReady(ctx context.Context, campaignID, title string) error {
	r.mu.RLock()
	fn := r.sourceReadyFn
	r.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(ctx, campaignID, title)
}

func (r *genkitRuntime) GeneratePosts(ctx context.Context, req content_plan.GeneratePostsRequest, onEvent content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error) {
	r.mu.RLock()
	fn := r.generatePostsFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

func (r *genkitRuntime) CheckBrief(ctx context.Context, campaignID string, onEvent consistency.OnEventFunc) (*consistency.BriefReview, error) {
	r.mu.RLock()
	fn := r.checkBriefFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, campaignID, onEvent)
}

func (r *genkitRuntime) CheckPosts(ctx context.Context, req consistency.PostsCheckRequest, onEvent consistency.OnEventFunc) (*consistency.PostsReview, error) {
	r.mu.RLock()
	fn := r.checkPostsFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req, onEvent)
}

// AnalyzeAsset runs the asset analysis flow. The analysis jobs treat
// ErrAnthropicUnavailable as transient and retry.
func (r *genkitRuntime) AnalyzeAsset(ctx context.Context, req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
	r.mu.RLock()
	fn := r.analyzeAssetFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req)
}

// DistillIdeas runs the idea distill flow. The distill job treats
// ErrAnthropicUnavailable as transient and retries.
func (r *genkitRuntime) DistillIdeas(ctx context.Context, req asset_analysis.DistillRequest) (*asset_analysis.DistillResponse, error) {
	r.mu.RLock()
	fn := r.distillIdeasFn
	r.mu.RUnlock()
	if fn == nil {
		return nil, ErrAnthropicUnavailable
	}
	return fn(ctx, req)
}

// rebuild fetches the current Anthropic key (if any), constructs a
// fresh Genkit instance with a fresh Anthropic plugin, re-registers
// the two flows, and atomically swaps the cached callbacks. Holding
// the write lock for the duration ensures handlers don't observe a
// half-rebuilt state.
//
// When no key is set, the runtime drops to the unavailable state:
// callbacks become nil, IsAnthropicAvailable returns false, and the
// previously-built genkit instance is left for the GC. Existing
// in-flight requests still hold a reference to the previous closures
// and continue running on the previous instance until they return.
func (r *genkitRuntime) rebuild(ctx context.Context, store secrets.Store) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	key, err := store.Get(ctx, secrets.NameAnthropicAPIKey)
	if errors.Is(err, secrets.ErrNotFound) {
		slog.WarnContext(ctx, "anthropic_api_key not configured; flows disabled",
			logging.AttrComponent, "genkit")
		r.contentPlanFn = nil
		r.postQualityFns = postQualityFns{}
		r.reviseFn = nil
		r.adaptFn = nil
		r.carryFn = nil
		r.enrichBriefFn = nil
		r.assistantFn = nil
		r.answerAssistantFn = nil
		r.sourceReadyFn = nil
		r.generatePostsFn = nil
		r.draftPostFn = nil
		r.checkBriefFn = nil
		r.checkPostsFn = nil
		r.analyzeAssetFn = nil
		r.distillIdeasFn = nil
		r.brandDistill = brand_distill.Callbacks{}
		r.g = nil
		r.plugin = nil
		return nil
	}
	if err != nil {
		return fmt.Errorf("genkit: read anthropic_api_key: %w", err)
	}

	plugin := &anthropic.Anthropic{APIKey: key}
	g := genkit.Init(ctx, genkit.WithPlugins(plugin))

	// The Provider now only builds the Anthropic call config (max tokens) the
	// flows pass; model SELECTION moved to the DB-backed modelconfig resolver,
	// which each flow consults per (flow, slot). The model-id args are
	// vestigial and ignored by CallConfig — kept until provider.go is trimmed.
	provider := llm.NewProvider()

	contentPlanFn, err := initContentPlan(g, r.cfg, provider, r.recorder, r.checker, r.embedder, r.hub, r.notifier, r.contentPlanRepos)
	if err != nil {
		return fmt.Errorf("init content plan: %w", err)
	}
	postQualityFns, err := initPostQuality(g, r.cfg, provider, r.recorder, r.checker, r.hub, r.notifier, r.limiter, r.postQualityRepos)
	if err != nil {
		return fmt.Errorf("init post quality: %w", err)
	}
	enrichBriefFn, err := initEnrichBrief(g, r.cfg, provider, r.recorder, r.checker, r.enrichBriefRepos)
	if err != nil {
		return fmt.Errorf("init enrich brief: %w", err)
	}
	// The targeted generation callback shares the content_plan flow
	// (already registered by initContentPlan above).
	generatePostsFn := content_plan.NewGeneratePostsCallback()
	// The draftPost generation flow (asset research → content-first drafts).
	draftPostFn, err := initDraftPost(g, r.cfg, provider, r.recorder, r.checker, r.draftPostRepos)
	if err != nil {
		return fmt.Errorf("init draft post: %w", err)
	}
	// Read-only brief + posts consistency review.
	checkBriefFn, checkPostsFn, err := initConsistency(g, r.cfg, provider, r.recorder, r.checker, r.hub, r.campaignAssistRepos.Campaigns, r.campaignAssistRepos.Posts)
	if err != nil {
		return fmt.Errorf("init consistency: %w", err)
	}
	// The campaign pack runs the planning, brief and review flows above as
	// its tools; the post pack writes through its own writer slot.
	campaignPack, err := campaign_assistant.NewPack(campaign_assistant.CampaignAssistantFlowConfig{
		Embedder:          r.embedder,
		Hub:               r.hub,
		Notifier:          r.notifier,
		ContentPlan:       contentPlanFn,
		EnrichBrief:       enrichBriefFn,
		Overview:          r.campaignOverviewSvc,
		GeneratePosts:     generatePostsFn,
		MaxGeneratePosts:  r.cfg.GeneratePostsMax,
		DraftPost:         draftPostFn,
		MaxDraftPosts:     r.cfg.DraftPostMax,
		ProposalThreshold: r.cfg.AssistantProposalThreshold,
		CheckBrief:        checkBriefFn,
		CheckPosts:        checkPostsFn,
		DeletePost:        deletePostFn(r.packDeps.Remove),
		CancelPost:        cancelPostFn(r.packDeps.Remove),
		QualityAuto:       r.qualityAuto,
	}, r.campaignAssistRepos)
	if err != nil {
		return fmt.Errorf("init campaign pack: %w", err)
	}
	postCfg := post_assistant.PostAssistantFlowConfig{
		Provider:        provider,
		Recorder:        r.recorder,
		MaxOutputTokens: r.cfg.MaxOutputTokens,
		Embedder:        r.embedder,
		Hub:             r.hub,
		CloneService:    r.cloneSvc,
		ThreadSplit:     r.threadSplitSvc,
		RestoreService:  r.restoreSvc,
		ScheduleService: r.scheduleSvc,
		NoteService:     r.noteSvc,
		Adapt:           r.postSets.adapt,
		Drift:           r.postSets.drift,
		PieceStats:      r.postSets.pieceStats,
		ProfileID:       r.postSets.profileID,
		QualityAuto:     r.qualityAuto,
		Notifier:        r.notifier,
	}
	postPack, err := post_assistant.NewPack(g, postCfg, r.postAssistRepos)
	if err != nil {
		return fmt.Errorf("init post pack: %w", err)
	}
	revise, err := post_assistant.NewReviser(g, postCfg, r.postAssistRepos)
	if err != nil {
		return fmt.Errorf("init post reviser: %w", err)
	}
	adaptCopy, err := post_assistant.NewAdapter(g, postCfg, r.postAssistRepos)
	if err != nil {
		return fmt.Errorf("init post adapter: %w", err)
	}
	carry, err := post_assistant.NewCarrier(g, postCfg, r.postAssistRepos)
	if err != nil {
		return fmt.Errorf("init carry-over writer: %w", err)
	}

	// The packs reach the review flows and the draft writer through this
	// rebuild's callbacks.
	pd := r.packDeps
	pd.Campaign, pd.Post = &campaignPack, &postPack
	pd.CheckBrief, pd.CheckPosts = checkBriefFn, checkPostsFn
	pd.Revise = func(ctx context.Context, postID, instruction, note string) (packs.Revised, error) {
		rev, err := revise(ctx, postID, instruction, note)
		versioned := err == nil
		if errors.Is(err, post_assistant.ErrVersionNotSaved) {
			err = nil
		}
		if err != nil {
			return packs.Revised{}, err
		}
		return packs.Revised{Content: rev.Content, Status: rev.Status, Versioned: versioned}, nil
	}
	pd.Compare = asset_compare.New(g, provider, r.recorder)
	pd.CheckBrand = brand_check.New(g, provider, r.recorder)
	pd.MoreLike = more_like_these.New(g, provider, r.recorder)
	pd.CommonThread = ideas_common.New(g, provider, r.recorder)
	if pd.Compose != nil {
		pd.Compose = pd.Compose.WithDrafter(ideaDrafter(r))
	}
	universal, err := assistant.Init(g, assistant.FlowConfig{
		Provider: provider,
		Recorder: r.recorder,
		Checker:  r.checker,
		// The orchestrator answers in a short envelope; the cap leaves room for
		// the thinking Claude 5.x models do by default.
		MaxOutputTokens: 4096,
		// Room for a read chain before the work: retrieving a post's assets
		// before its edit, or an overview before a plan. At most one heavy
		// sub-flow runs per message whatever the cap: the campaign tools
		// reserve it.
		MaxTurns: 6,
		// The warmed grammar key only matches with the stable tool order.
		PrewarmTools: r.cfg.AnthropicStableToolOrder,
	}, r.assistantRepos, packs.All(pd)...)
	if err != nil {
		return fmt.Errorf("init assistant: %w", err)
	}

	analysisFlows, err := initAssetAnalysis(g, r.cfg, provider, r.recorder, r.checker)
	if err != nil {
		return fmt.Errorf("init asset analysis: %w", err)
	}
	brandDistill, err := initBrandDistill(g, provider, r.recorder, r.checker)
	if err != nil {
		return err
	}

	r.g = g
	r.plugin = plugin
	r.analyzeAssetFn = analysisFlows.analyze
	r.distillIdeasFn = analysisFlows.distill
	r.brandDistill = brandDistill
	r.contentPlanFn = contentPlanFn
	r.postQualityFns = postQualityFns
	r.enrichBriefFn = enrichBriefFn
	r.assistantFn = universal.Run
	r.answerAssistantFn = universal.Answer
	r.sourceReadyFn = universal.SourceReady
	r.generatePostsFn = generatePostsFn
	r.draftPostFn = draftPostFn
	r.checkBriefFn = checkBriefFn
	r.checkPostsFn = checkPostsFn
	r.reviseFn = revise
	r.adaptFn = adaptCopy
	r.carryFn = carry
	slog.InfoContext(ctx, "anthropic flows rebuilt",
		logging.AttrComponent, "genkit")
	return nil
}

// cancelPostFn is remove's Cancel, or nil without one.
func cancelPostFn(remove packs.PostRemover) func(context.Context, string, string) error {
	if remove == nil {
		return nil
	}
	return remove.Cancel
}

// deletePostFn is remove's Delete, or nil without a remover.
func deletePostFn(remove packs.PostRemover) func(context.Context, *models.Post, string) (bool, error) {
	if remove == nil {
		return nil
	}
	return remove.Delete
}
