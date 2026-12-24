// Package branddistill reads a workspace's website, documents and answers
// and proposes the voices, audiences, guardrails and facts in them. A run
// collects its sources as assets, reads them for passages quoted word for
// word, composes a proposal, grounds every item against those passages and
// waits for the user. Nothing is brand material until the user commits it.
package branddistill

import (
	"context"
	"errors"
	"expvar"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/brand_distill"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/firecrawl"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/vendors"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/assetsource"
	"github.com/ogen-app/ogen/src/usecase/brandsource"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/runslot"
	"github.com/ogen-app/ogen/src/usecase/urlimport"
)

// Entitlement features: the gate and the monthly allowance.
const (
	FeatureGate    = "brand_distill"
	FeatureMonthly = "brand_distills_per_month"
)

const (
	logComponent = "branddistill"
	eventType    = "brand.distill.updated"
	// collectTimeout is how long a run waits for its sources to be ingested
	// before reading what is ready.
	collectTimeout = 15 * time.Minute
	// maxReadTokens caps what one run reads across its sources.
	maxReadTokens = 400_000
	// minPageWords is the least text a website page needs to be read.
	minPageWords = 200
	// MaxRefines caps the answer rounds of one run chain.
	MaxRefines = 3
	// ExpireAfter is how long a proposal waits to be committed.
	ExpireAfter = 30 * 24 * time.Hour
	// ListLimit is how many runs the list returns.
	ListLimit = 10
)

var (
	runsTotal       = expvar.NewMap("ogen_brand_distill_runs_total")
	droppedTotal    = expvar.NewMap("ogen_brand_distill_dropped_total")
	committedTotal  = expvar.NewMap("ogen_brand_distill_committed_total")
	candidatesTotal = expvar.NewInt("ogen_brand_distill_candidates_total")
)

var (
	// ErrUnavailable means runs cannot run here: no job queue or no model.
	ErrUnavailable = errors.New("brand distillation is not available")
	// ErrInProgress means the workspace already has an open run; it is
	// returned with that run.
	ErrInProgress = errors.New("a brand distillation run is in progress")
	// ErrScrapingUnavailable means a website was given but pages cannot be
	// imported here.
	ErrScrapingUnavailable = errors.New("url scraping is not configured")
	// ErrNotReady means the run has no proposal waiting; it comes as a
	// *NotReadyError saying why.
	ErrNotReady = errors.New("the run has no proposal waiting")
	// ErrSuperseded means answers made a newer run that holds the proposal
	// now; it comes as a *MovedError naming that run.
	ErrSuperseded = errors.New("answers made a newer proposal")
	// ErrCommitted means the run was committed already.
	ErrCommitted = errors.New("the run was committed already")
	// ErrRefineLimit means the run chain has had all its answer rounds.
	ErrRefineLimit = errors.New("no more answer rounds for this run")
	// ErrWaiting tells the job to come back: sources are still ingesting.
	ErrWaiting = errors.New("sources are still being ingested")
	// ErrMapDeferred is what a Mapper returns when the site map is made
	// elsewhere (river-service): Prepare stops, and is called again with a
	// Mapper holding the map's result.
	ErrMapDeferred = errors.New("the site map is made elsewhere")
)

// InputError is a request that cannot be accepted as given. Code is
// machine-readable, Msg is safe to show, ProposalID names the item at fault.
type InputError struct {
	Code       string
	Msg        string
	ProposalID string
}

func (e *InputError) Error() string { return e.Msg }

// NotReadyError is ErrNotReady for a run in Status, or for a read, which has
// no proposal of its own.
type NotReadyError struct {
	Status models.BrandDistillStatus
	Read   bool
}

func (e *NotReadyError) Error() string {
	switch {
	case e.Read:
		return "a source read has no proposal of its own; save or answer its run"
	case e.Status.Open():
		return "the run is still reading your brand; its proposal is not ready yet"
	case e.Status == models.BrandDistillStatusDiscarded:
		return "the run was discarded"
	case e.Status == models.BrandDistillStatusExpired:
		return "the run's proposal expired; read your brand again"
	case e.Status == models.BrandDistillStatusFailed:
		return "the run failed and has no proposal"
	}
	return ErrNotReady.Error()
}

func (e *NotReadyError) Is(target error) bool { return target == ErrNotReady }

// MovedError is a refusal of a run whose proposal moved to its refine,
// ChildID: Err is ErrSuperseded once the refine is ready, ErrInProgress while
// it composes. Child is that run, nil when it could not be read.
type MovedError struct {
	Err     error
	ChildID string
	Child   *models.BrandDistillRun
}

func (e *MovedError) Error() string { return e.Err.Error() }

func (e *MovedError) Unwrap() error { return e.Err }

// proposalWaiting is nil when the run's proposal waits to be saved or answered, and
// otherwise says where it went or why there is none.
func proposalWaiting(run *models.BrandDistillRun) error {
	switch {
	case run.ReadOf != nil:
		return &NotReadyError{Status: run.Status, Read: true}
	case run.Status == models.BrandDistillStatusCommitted:
		return ErrCommitted
	case run.Status == models.BrandDistillStatusSuperseded && run.ChildRunID != nil:
		return &MovedError{Err: ErrSuperseded, ChildID: *run.ChildRunID}
	case run.Status != models.BrandDistillStatusReady || run.Proposal == nil:
		return &NotReadyError{Status: run.Status}
	case run.ChildRunID != nil:
		// A refine is composing a newer proposal from this one.
		return &MovedError{Err: ErrInProgress, ChildID: *run.ChildRunID}
	}
	return nil
}

// withChild adds the refine a MovedError names, so a client can follow it
// without asking again; other errors pass through.
func (s *Service) withChild(ctx context.Context, err error) error {
	if m, ok := errors.AsType[*MovedError](err); ok && m.Child == nil {
		if child, gerr := s.repos.Runs.Get(ctx, m.ChildID); gerr == nil {
			m.Child = child
		}
	}
	return err
}

// Input error codes.
const (
	CodeEmptyRequest   = "empty_request"
	CodeInvalidURL     = "invalid_url"
	CodeUnknownAsset   = "unknown_asset"
	CodeAssetFailed    = "asset_failed"
	CodeTooMany        = "too_many"
	CodeInvalidAnswer  = "invalid_answer"
	CodeUnknownItem    = "unknown_proposal_item"
	CodeInvalidItem    = "invalid_item"
	CodeNothingToSave  = "nothing_to_save"
	CodeUnknownQuestID = "unknown_question"
)

// Request limits.
const (
	MaxAssets        = 20
	MaxAnswers       = 12
	MaxAnswerBytes   = 2 << 10
	MaxQuestionBytes = 500
)

// Jobs queues a run's job. *queues.Enqueuer implements it.
type Jobs interface {
	EnqueueDistillBrand(ctx context.Context, tenantID, runID string) error
}

// Mapper lists a site's pages. *firecrawl.Client implements it.
type Mapper interface {
	Map(ctx context.Context, in firecrawl.MapRequest) ([]firecrawl.Link, error)
}

// Importer imports a page as a URL asset. *urlimport.Service implements it.
type Importer interface {
	Configured(ctx context.Context) bool
	Import(ctx context.Context, in urlimport.Input) (*urlimport.Result, error)
}

// Recorder meters vendor calls. *usage.Recorder implements it.
type Recorder interface {
	Record(ctx context.Context, vendor, feature string, ev vendors.MeterEvent)
}

// Notifier tells the run's author it finished. *notify.Service implements
// it.
type Notifier interface {
	Emit(ctx context.Context, userID string, spec notify.Spec) error
}

// Flows are the two stages of the brand_distill flow. Ready reports whether
// they can run now (an Anthropic key is set); nil means always.
type Flows struct {
	Extract func(ctx context.Context, req brand_distill.ExtractRequest) (*brand_distill.ExtractResponse, error)
	Compose func(ctx context.Context, req brand_distill.ComposeRequest) (*brand_distill.ComposeResponse, error)
	Ready   func() bool
}

// Repos are the stores a run reads and writes.
type Repos struct {
	Runs   repository.BrandDistillRepository
	Assets repository.AssetRepository
	Chunks assetsource.Chunks
	Brands repository.BrandRepository
	// Slots keeps the detached-run slots of the runs' model stages; nil
	// runs them only inline.
	Slots runslot.Store
}

// Deps are the collaborators that may be absent: without Mapper or Importer
// a website cannot be read; without Recorder or Notifier nothing is metered
// or announced.
type Deps struct {
	Mapper   Mapper
	Importer Importer
	Marker   *brandsource.Marker
	Recorder Recorder
	Notifier Notifier
}

// Service runs brand distillations.
type Service struct {
	db      *bun.DB
	repos   Repos
	limiter *entitlements.Limiter
	hub     eventhub.Hub
	jobs    Jobs
	deps    Deps
	flows   atomic.Pointer[Flows]
	now     func() time.Time
}

// New builds the service. jobs, limiter and hub may be nil.
func New(db *bun.DB, repos Repos, limiter *entitlements.Limiter, hub eventhub.Hub, jobs Jobs, deps Deps) *Service {
	return &Service{db: db, repos: repos, limiter: limiter, hub: hub, jobs: jobs, deps: deps, now: time.Now}
}

// SetFlows binds the model stages; nil unbinds them (no Anthropic key).
func (s *Service) SetFlows(f *Flows) { s.flows.Store(f) }

// SetClock replaces the clock; tests only.
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// Available reports whether a run could be started and finished here.
func (s *Service) Available() bool {
	f := s.flows.Load()
	return s.jobs != nil && f != nil && (f.Ready == nil || f.Ready())
}

// EventPayload is the SSE body of a brand.distill.updated frame. The proposal
// is never in it; the client reads it once the run is ready.
type EventPayload struct {
	ID          string                    `json:"id"`
	Status      models.BrandDistillStatus `json:"status"`
	ParentRunID *string                   `json:"parentRunId"`
	ChildRunID  *string                   `json:"childRunId"`
	Sources     []EventSource             `json:"sources"`
	Counts      Counts                    `json:"counts"`
	Failure     *Failure                  `json:"failure,omitempty"`
	// ReadOf, Coverage and Reads are set for incremental runs and their
	// reads: a read's event names its run, and the run's event carries every
	// read and the coverage they add up to.
	ReadOf   *string                           `json:"readOf,omitempty"`
	Coverage map[string]models.DistillCoverage `json:"coverage,omitempty"`
	Reads    []EventRead                       `json:"reads,omitempty"`
}

// EventRead is one read of an incremental run.
type EventRead struct {
	ID       string                            `json:"id"`
	Kind     string                            `json:"kind"`
	Status   models.BrandDistillStatus         `json:"status"`
	Sources  []EventSource                     `json:"sources"`
	Coverage map[string]models.DistillCoverage `json:"coverage,omitempty"`
	Failure  *Failure                          `json:"failure,omitempty"`
}

// EventSource is one source's progress.
type EventSource struct {
	AssetID string `json:"assetId"`
	Status  string `json:"status"`
}

// Counts is how much a proposal holds.
type Counts struct {
	Voices     int `json:"voices"`
	Audiences  int `json:"audiences"`
	Guardrails int `json:"guardrails"`
	Facts      int `json:"facts"`
	// Positioning counts the statement and the differentiators.
	Positioning int `json:"positioning"`
	Questions   int `json:"questions"`
}

// Failure is why a run failed.
type Failure struct {
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// CountsOf counts a proposal's items.
func CountsOf(p *models.BrandProposal) Counts {
	if p == nil {
		return Counts{}
	}
	g := len(p.Guardrails.MayClaim) + len(p.Guardrails.NeverClaim) + len(p.Guardrails.BannedWords)
	if p.Guardrails.Disclaimer != nil {
		g++
	}
	pos := len(p.Positioning.Differentiators)
	if p.Positioning.Statement != nil {
		pos++
	}
	return Counts{Voices: len(p.Voices), Audiences: len(p.Audiences), Guardrails: g, Facts: len(p.Facts), Questions: len(p.Questions), Positioning: pos}
}

// FailureOf is the run's failure, nil unless it failed.
func FailureOf(run *models.BrandDistillRun) *Failure {
	if run.Status != models.BrandDistillStatusFailed {
		return nil
	}
	return &Failure{Code: run.FailureCode, Reason: run.FailureReason}
}

// Topic is the SSE topic of a run.
func Topic(runID string) string { return "entity:brand_distill:" + runID }

// publish sends the run's state to its topic. Best effort.
func (s *Service) publish(ctx context.Context, run *models.BrandDistillRun) {
	if s.hub == nil {
		return
	}
	tenantID, _ := tenantctx.From(ctx)
	payload := EventPayload{
		ID: run.ID, Status: run.Status, ParentRunID: run.ParentRunID, ChildRunID: run.ChildRunID,
		Sources: eventSources(run.Sources), Counts: CountsOf(run.Proposal), Failure: FailureOf(run),
		ReadOf: run.ReadOf, Coverage: run.Coverage,
	}
	if run.Incremental {
		reads, err := s.repos.Runs.ListReads(ctx, nil, run.ID)
		if err != nil {
			s.warn(ctx, "list a run's reads for its event", run.ID, err)
		}
		payload.Reads = make([]EventRead, 0, len(reads))
		for i := range reads {
			r := &reads[i]
			payload.Reads = append(payload.Reads, EventRead{
				ID: r.ID, Kind: r.ReadKind(), Status: r.Status, Sources: eventSources(r.Sources), Coverage: r.Coverage, Failure: FailureOf(r),
			})
		}
	}
	_ = s.hub.Publish(ctx, eventhub.Event{Topic: Topic(run.ID), TenantID: tenantID, Type: eventType, Payload: payload})
}

func eventSources(in []models.DistillSource) []EventSource {
	out := make([]EventSource, 0, len(in))
	for _, src := range in {
		out = append(out, EventSource{AssetID: src.AssetID, Status: src.Status})
	}
	return out
}

// publishRun publishes the run a read belongs to, so a client watching the
// run sees each read move.
func (s *Service) publishRun(ctx context.Context, read *models.BrandDistillRun) {
	if s.hub == nil || read.ReadOf == nil {
		return
	}
	if run, err := s.repos.Runs.Get(ctx, *read.ReadOf); err == nil {
		s.publish(ctx, run)
	}
}

// save writes the named columns and publishes the run. A failed write is
// returned: the job retries it.
//
// It writes only while the stored run is open: a run discarded while the job
// worked returns repository.ErrBrandDistillClosed, and the job stops.
func (s *Service) save(ctx context.Context, run *models.BrandDistillRun, columns ...string) error {
	if err := s.repos.Runs.SaveOpen(ctx, run, columns...); err != nil {
		return err
	}
	s.publish(ctx, run)
	s.publishRun(ctx, run)
	return nil
}

// fail settles a run as failed, releases its charge, hands a refine's parent
// back its proposal and tells the author. A run closed meanwhile is left as
// it is.
func (s *Service) fail(ctx context.Context, run *models.BrandDistillRun, code, reason string) {
	run.Status, run.FailureCode, run.FailureReason = models.BrandDistillStatusFailed, code, reason
	if err := s.save(ctx, run, "status", "failure_code", "failure_reason", "sources"); err != nil {
		if !errors.Is(err, repository.ErrBrandDistillClosed) {
			slog.WarnContext(ctx, "could not fail the brand distillation", logging.AttrComponent, logComponent,
				"run_id", run.ID, logging.AttrError, err)
		}
		return
	}
	s.unlinkParent(ctx, run)
	// An incremental run's reads used the model already, so its charge is
	// spent even when composing fails.
	if run.Charged && !run.Incremental {
		if err := s.repos.Runs.ReleaseCharge(ctx, run.ID); err != nil {
			slog.WarnContext(ctx, "could not release the charge", logging.AttrComponent, logComponent, "run_id", run.ID, logging.AttrError, err)
		}
	}
	runsTotal.Add("failed/"+code, 1)
	s.announce(ctx, run)
}

// unlinkParent hands a refine's parent its proposal back once the refine
// fails or is discarded: the parent stays ready and can be committed or
// refined again. Best effort.
func (s *Service) unlinkParent(ctx context.Context, child *models.BrandDistillRun) {
	if child.ParentRunID == nil {
		return
	}
	parent, err := s.repos.Runs.Get(ctx, *child.ParentRunID)
	if err != nil || parent.ChildRunID == nil || *parent.ChildRunID != child.ID {
		return
	}
	parent.ChildRunID = nil
	if err := s.repos.Runs.Save(ctx, s.db, parent, "child_run_id"); err != nil {
		s.warn(ctx, "unlink a failed refine from its run", parent.ID, err)
		return
	}
	s.publish(ctx, parent)
}

// supersedeParent closes a refine's parent once the refine is ready.
func (s *Service) supersedeParent(ctx context.Context, child *models.BrandDistillRun) {
	if child.ParentRunID == nil {
		return
	}
	parent, err := s.repos.Runs.Get(ctx, *child.ParentRunID)
	if err != nil || parent.Status != models.BrandDistillStatusReady || parent.ChildRunID == nil || *parent.ChildRunID != child.ID {
		return
	}
	parent.Status = models.BrandDistillStatusSuperseded
	if err := s.repos.Runs.Save(ctx, s.db, parent, "status"); err != nil {
		s.warn(ctx, "supersede a refined run", parent.ID, err)
		return
	}
	s.publish(ctx, parent)
}

// announce tells the run's author it is ready or failed. Best effort.
func (s *Service) announce(ctx context.Context, run *models.BrandDistillRun) {
	// A read is followed where it was added; only its run is announced.
	if s.deps.Notifier == nil || run.CreatedBy == nil || run.ReadOf != nil {
		return
	}
	spec := notify.Spec{
		EntityType: "brand_distill",
		EntityID:   run.ID,
		ActionURL:  "/foundation/read/" + run.ID,
		DedupeKey:  "brand_distill." + string(run.Status) + ":" + run.ID,
	}
	switch run.Status {
	case models.BrandDistillStatusReady:
		c := CountsOf(run.Proposal)
		spec.Level, spec.Type, spec.Title = models.NotificationLevelSuccess, "brand_distill.ready", "Your brand is ready to review"
		spec.Body = "Ogen read your material and proposes voices, audiences, guardrails and facts. Nothing is saved until you say so."
		spec.Data = map[string]any{"voices": c.Voices, "audiences": c.Audiences, "guardrails": c.Guardrails, "facts": c.Facts}
	case models.BrandDistillStatusFailed:
		spec.Level, spec.Type, spec.Title = models.NotificationLevelError, "brand_distill.failed", "Couldn't read your brand"
		spec.Body = run.FailureReason
		spec.Data = map[string]any{"code": run.FailureCode}
	default:
		return
	}
	_ = s.deps.Notifier.Emit(ctx, *run.CreatedBy, spec)
}
