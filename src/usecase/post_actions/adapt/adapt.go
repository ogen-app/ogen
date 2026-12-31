// Package adapt makes a set's original into drafts for several platforms or
// accounts in one request: each written for its platform by the writer, or
// copied as it is, landing in the original's set and dated by the campaign's
// scheduling defaults. A dry run proposes the drafts without creating
// anything, and a create can take exactly the drafts a dry run proposed.
package adapt

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"
	"golang.org/x/sync/errgroup"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// Limits of one adapt request: the targets and how many are written at once.
const (
	MaxTargets  = 8
	maxParallel = 3
)

// How long a target and the whole request may take.
var (
	targetTimeout  = 90 * time.Second
	requestTimeout = 4 * time.Minute
)

// Modes.
const (
	// ModeRewrite has the writer write each copy for its platform.
	ModeRewrite = "rewrite"
	// ModeCopy copies the text word for word, splitting a thread as
	// Duplicate does.
	ModeCopy = "copy"
)

// Schedules.
const (
	// ScheduleSpread puts one post a day per platform after the original, at
	// the campaign's time.
	ScheduleSpread = "spread"
	// ScheduleSameTime gives every copy the original's date.
	ScheduleSameTime = "same_time"
	// ScheduleUnscheduled leaves every copy without a date.
	ScheduleUnscheduled = "unscheduled"
)

// Codes of a target that wasn't made.
const (
	CodeWriterFailed   = "writer_failed"
	CodeThreadTooLong  = "thread_too_long"
	CodeUsageLimit     = "usage_limit_exceeded"
	CodeAccountInPiece = "account_already_in_piece"
	CodeTimeout        = "timeout"
	CodeSourceChanged  = "source_changed"
	CodeInternal       = "internal"
)

// Codes of a request refused before anything is done.
const (
	CodeNoTargets      = "no_targets"
	CodeTooManyTargets = "too_many_targets"
	CodeDuplicate      = "duplicate_target"
	CodeInvalidPlatfrm = "invalid_platform"
	CodeInvalidType    = "invalid_post_type"
	CodeAccountGone    = "account_unavailable"
	CodeInvalidDraft   = "invalid_draft"
	CodeInvalidMode    = "invalid_mode"
	CodeInvalidSched   = "invalid_schedule"
)

// featurePosts is the plan's cap on the posts a workspace makes.
const featurePosts = "posts_total"

// ErrPostNotFound is returned when the post doesn't exist in this tenant.
var ErrPostNotFound = errors.New("post not found")

// ErrWriterUnavailable is returned for a rewrite without a writer.
var ErrWriterUnavailable = errors.New("writing for each platform is not available")

// Error refuses a request before anything is done: Code, and the target it
// is about when one.
type Error struct {
	Code   string
	Target *Target
	Msg    string
}

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

func refuse(code string, t *Target, format string, args ...any) *Error {
	return &Error{Code: code, Target: t, Msg: fmt.Sprintf(format, args...)}
}

// Target is a platform, and optionally a post type and an account, to adapt
// the original for.
type Target struct {
	PlatformID string `json:"platform_id"`
	// PostType is the copy's type; empty picks it as Duplicate does.
	PostType        string `json:"post_type,omitempty"`
	SocialAccountID string `json:"social_account_id,omitempty"`
}

// key is what a set is keyed by for the target.
func (t Target) key() string { return piece.AccountKey(t.SocialAccountID, t.PlatformID) }

// Draft is a proposed copy: what a create would make.
type Draft struct {
	Target         Target                `json:"target"`
	Content        string                `json:"content"`
	ThreadSegments models.ThreadSegments `json:"thread_segments"`
	ScheduledAt    *time.Time            `json:"scheduled_at"`
}

// Failure is a target that wasn't made, and why. A CodeThreadTooLong
// failure says how many posts the thread would have and how many it may.
type Failure struct {
	Target   Target `json:"target"`
	Code     string `json:"code"`
	Posts    int    `json:"posts,omitzero"`
	MaxPosts int    `json:"max_posts,omitzero"`
}

// TargetResult is one target's outcome, as Progress reports it: its draft
// (dry run), its post (create), or its failure code, with a too-long
// thread's posts and cap.
type TargetResult struct {
	Target   Target
	Draft    *Draft
	Post     *models.Post
	Code     string
	Posts    int
	MaxPosts int
}

// fail records err as r's failure.
func (r *TargetResult) fail(ctx context.Context, err error) {
	r.Code = failureCode(ctx, err)
	if e, ok := errors.AsType[*threadsplit.TooLongError](err); ok {
		r.Posts, r.MaxPosts = e.Posts, e.Max
	}
}

// Input is one adapt request.
type Input struct {
	Targets  []Target
	Mode     string
	Schedule string
	DryRun   bool
	// Drafts, when set, creates exactly these, with no writer: Targets, Mode
	// and Schedule are ignored.
	Drafts []Draft
	// Original and OriginalDigest, when set, are the original the drafts
	// were written from and the piece.TextDigest of its text then. A request
	// whose set has another original now, or whose original's text changed,
	// is refused with CodeSourceChanged, and creates nothing.
	Original       string
	OriginalDigest string
	Actor          string
	// Progress, when set, is called as each target is written (dry run) or
	// created, or fails.
	Progress func(TargetResult)
}

// Result is what a request made: posts (create) or drafts (dry run), and
// the targets that failed, each in request order.
type Result struct {
	Posts  []*models.Post
	Drafts []Draft
	Failed []Failure
}

// Writer writes original postID's copy for a platform and post type, and
// returns it with the post type it is.
type Writer func(ctx context.Context, postID, platformID, postType string) (content, resolvedPostType string, err error)

// Service adapts. Construct with New.
type Service struct {
	db        *bun.DB
	posts     repository.PostRepository
	platforms repository.PlatformRepository
	pieces    *piece.Service
	clone     *clone.Service
	access    *platformaccess.Checker
	writer    Writer
	// enforce checks the workspace's AI spending limit; nil allows all.
	enforce func(context.Context) error
	// limiter holds a create to the plan's posts_total; nil allows all.
	limiter *entitlements.Limiter
	// canWrite reports whether the writer is configured now; nil is always.
	canWrite func() bool
	now      func() time.Time
	// beforeCreate, in tests, runs before each copy is created.
	beforeCreate func()
}

// WithWriterCheck makes a rewrite unavailable while canWrite reports no
// writer (no model key configured).
func (s *Service) WithWriterCheck(canWrite func() bool) *Service {
	s.canWrite = canWrite
	return s
}

// WithLimiter holds each create to the plan's cap on posts.
func (s *Service) WithLimiter(l *entitlements.Limiter) *Service {
	s.limiter = l
	return s
}

// New wires a Service. writer may be nil (rewrite unavailable); enforce may
// be nil.
func New(db *bun.DB, posts repository.PostRepository, platformRepo repository.PlatformRepository, pieces *piece.Service, cloneSvc *clone.Service, access *platformaccess.Checker, writer Writer, enforce func(context.Context) error) *Service {
	return &Service{db: db, posts: posts, platforms: platformRepo, pieces: pieces, clone: cloneSvc, access: access,
		writer: writer, enforce: enforce, now: time.Now}
}

// job is one target to make, in request order.
type job struct {
	index    int
	target   Target
	platform *models.Platform
	draft    *Draft // given (Input.Drafts)
	at       *time.Time
}

// Adapt makes the set's original of postID into drafts for in's targets. Its
// source is always the set's original: postID in no set becomes one.
// Validation is all or nothing, before anything is written; after it, a
// target that fails is listed in Failed and the others go on. A create that
// would pass the plan's posts_total returns its *QuotaExceededError and
// makes nothing.
func (s *Service) Adapt(ctx context.Context, postID string, in Input) (*Result, error) {
	original, err := s.source(ctx, postID)
	if err != nil {
		return nil, err
	}
	if !writtenFrom(original.ID, original.Content, in) {
		return nil, refuse(CodeSourceChanged, nil, "the original changed since the drafts were written")
	}
	all, err := s.validate(ctx, in)
	if err != nil {
		return nil, err
	}
	// Each target's outcome, in request order.
	outcomes := make([]TargetResult, len(all))
	jobs := s.skipInPiece(original, all, in, outcomes)
	if len(jobs) == 0 {
		return nil, refuse(CodeAccountInPiece, nil, "every target already has a post in the set")
	}
	rewrite := len(in.Drafts) == 0 && in.Mode == ModeRewrite
	if err := s.readyWriter(ctx, rewrite && needsWriter(original, jobs)); err != nil {
		return nil, err
	}
	if len(in.Drafts) == 0 {
		if err := s.plan(ctx, original, jobs, in.Schedule); err != nil {
			return nil, err
		}
	}
	snap, quota, err := s.readyCreate(ctx, original.ID, len(jobs), in)
	if err != nil {
		return nil, err
	}
	// The snapshot is the original's text the copies record as their base,
	// read under the set's lock: drafts written from another text fail.
	if snap != nil && !writtenFrom(original.ID, snap.Content, in) {
		for _, j := range jobs {
			outcomes[j.index] = TargetResult{Target: j.target, Code: CodeSourceChanged}
		}
	} else {
		for k, r := range s.run(ctx, original, jobs, in, rewrite, snap) {
			outcomes[jobs[k].index] = r
		}
	}
	res := &Result{Posts: []*models.Post{}, Drafts: []Draft{}, Failed: []Failure{}}
	if snap != nil {
		if err := s.finish(ctx, snap, outcomes, in.Actor); err != nil {
			return nil, err
		}
	}
	for _, o := range outcomes {
		res.add(o)
	}
	s.dispatchCrossing(ctx, quota, len(res.Posts))
	return res, nil
}

// readyCreate readies a create of n copies of originalID: the plan must
// have room for all n posts, and the set is snapshotted. A dry run creates
// nothing and needs neither.
func (s *Service) readyCreate(ctx context.Context, originalID string, n int, in Input) (*piece.Snapshotted, entitlements.Decision, error) {
	if in.DryRun {
		return nil, entitlements.Decision{}, nil
	}
	var quota entitlements.Decision
	if tenantID, ok := tenantctx.From(ctx); ok {
		var err error
		if quota, err = s.limiter.RequireAmount(ctx, tenantID, featurePosts, int64(n)); err != nil {
			return nil, quota, err
		}
	}
	snap, err := s.pieces.EnsureSnapshot(ctx, originalID, in.Actor)
	if err != nil {
		return nil, quota, fmt.Errorf("ready the set: %w", err)
	}
	return snap, quota, nil
}

// dispatchCrossing tells the workspace it neared or reached its posts cap
// with the made posts it checked room for.
func (s *Service) dispatchCrossing(ctx context.Context, quota entitlements.Decision, made int) {
	if tenantID, ok := tenantctx.From(ctx); ok {
		s.limiter.DispatchCrossingMade(ctx, tenantID, quota, int64(made))
	}
}

// readyWriter checks, when a request needs the writer, that it is
// configured and the spending limit allows it.
func (s *Service) readyWriter(ctx context.Context, needed bool) error {
	if !needed {
		return nil
	}
	if s.writer == nil || s.canWrite != nil && !s.canWrite() {
		return ErrWriterUnavailable
	}
	return s.checkSpend(ctx)
}

// writtenFrom reports whether in's drafts were written from original
// originalID holding text; true when in doesn't say what they were written
// from.
func writtenFrom(originalID, text string, in Input) bool {
	return (in.Original == "" || in.Original == originalID) &&
		(in.OriginalDigest == "" || in.OriginalDigest == piece.TextDigest(text))
}

// needsWriter reports whether any job is written for another platform than
// the original's; a copy for its own platform is free.
func needsWriter(original *models.Post, jobs []job) bool {
	return slices.ContainsFunc(jobs, func(j job) bool { return j.draft == nil && j.target.PlatformID != original.PlatformID })
}

// finish reads the created posts again once all are made, so each shows the
// whole set, and dissolves a set made for this request that no copy joined.
func (s *Service) finish(ctx context.Context, snap *piece.Snapshotted, outcomes []TargetResult, actor string) error {
	var ids []string
	for _, o := range outcomes {
		if o.Post != nil {
			ids = append(ids, o.Post.ID)
		}
	}
	if len(ids) == 0 {
		if snap.Created {
			return s.pieces.DissolveIfAlone(ctx, snap.PieceID, actor)
		}
		return nil
	}
	posts, err := s.posts.Query(ctx, models.PostQuery{IDs: ids})
	if err != nil {
		return err
	}
	for i := range outcomes {
		if o := outcomes[i].Post; o != nil {
			if k := slices.IndexFunc(posts, func(p models.Post) bool { return p.ID == o.ID }); k >= 0 {
				outcomes[i].Post = &posts[k]
			}
		}
	}
	return nil
}

// source is the set's original of postID: postID itself when it is the
// original or in no set.
func (s *Service) source(ctx context.Context, postID string) (*models.Post, error) {
	post, err := s.posts.GetByID(ctx, postID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPostNotFound
	}
	if err != nil || post.Piece == nil || post.Piece.IsOriginal {
		return post, err
	}
	return s.posts.GetByID(ctx, post.Piece.OriginalPostID)
}

// add files one target's outcome.
func (r *Result) add(o TargetResult) {
	switch {
	case o.Code != "":
		r.Failed = append(r.Failed, Failure{Target: o.Target, Code: o.Code, Posts: o.Posts, MaxPosts: o.MaxPosts})
	case o.Draft != nil:
		r.Drafts = append(r.Drafts, *o.Draft)
	case o.Post != nil:
		r.Posts = append(r.Posts, o.Post)
	}
}

// checkSpend refuses a rewrite the workspace's spending limit blocks.
func (s *Service) checkSpend(ctx context.Context) error {
	if s.enforce == nil {
		return nil
	}
	return s.enforce(ctx)
}

// validate checks every target (or draft) of in, all or nothing.
func (s *Service) validate(ctx context.Context, in Input) ([]job, error) {
	targets := in.Targets
	if len(in.Drafts) > 0 {
		targets = make([]Target, len(in.Drafts))
		for i, d := range in.Drafts {
			targets[i] = d.Target
		}
	} else {
		if in.Mode != ModeRewrite && in.Mode != ModeCopy {
			return nil, refuse(CodeInvalidMode, nil, "mode must be rewrite or copy")
		}
		if !slices.Contains([]string{ScheduleSpread, ScheduleSameTime, ScheduleUnscheduled}, in.Schedule) {
			return nil, refuse(CodeInvalidSched, nil, "schedule must be spread, same_time or unscheduled")
		}
	}
	switch {
	case len(targets) == 0:
		return nil, refuse(CodeNoTargets, nil, "no targets")
	case len(targets) > MaxTargets:
		return nil, refuse(CodeTooManyTargets, nil, "at most %d targets", MaxTargets)
	}
	jobs := make([]job, len(targets))
	seen := map[string]bool{}
	for i, t := range targets {
		p, err := s.checkTarget(ctx, t)
		if err != nil {
			return nil, err
		}
		if seen[t.key()] {
			return nil, refuse(CodeDuplicate, &targets[i], "two targets share an account")
		}
		seen[t.key()] = true
		jobs[i] = job{index: i, target: t, platform: p}
		if len(in.Drafts) > 0 {
			d := in.Drafts[i]
			if d.Content == "" {
				return nil, refuse(CodeInvalidDraft, &targets[i], "a draft needs content")
			}
			jobs[i].draft, jobs[i].at = &d, d.ScheduledAt
		}
	}
	return jobs, nil
}

// checkTarget checks a target's platform, post type and account.
func (s *Service) checkTarget(ctx context.Context, t Target) (*models.Platform, error) {
	p, err := s.platforms.GetByID(ctx, t.PlatformID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, refuse(CodeInvalidPlatfrm, &t, "unknown platform")
	}
	if err != nil {
		return nil, err
	}
	if s.access != nil {
		ok, err := s.access.Visible(ctx, p)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, refuse(CodeInvalidPlatfrm, &t, "the workspace can't use this platform")
		}
	}
	if _, ok := p.PostTypes[t.PostType]; t.PostType != "" && !ok {
		return nil, refuse(CodeInvalidType, &t, "the platform has no %q posts", t.PostType)
	}
	if t.SocialAccountID == "" {
		return p, nil
	}
	account := new(models.SocialAccount)
	err = s.db.NewSelect().Model(account).
		Where("sa.id = ? AND sa.is_active AND sa.deleted_at IS NULL", t.SocialAccountID).
		Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) || err == nil && account.Platform != p.ZernioID {
		return nil, refuse(CodeAccountGone, &t, "the account isn't connected on this platform")
	}
	if err != nil {
		return nil, err
	}
	return p, nil
}

// skipInPiece records the jobs whose account already has a post in the
// original's set as failed in outcomes, and returns the others. The
// original's own account is always in it.
func (s *Service) skipInPiece(original *models.Post, all []job, in Input, outcomes []TargetResult) []job {
	taken := map[string]bool{piece.AccountKey(original.SocialAccountID, original.PlatformID): true}
	if original.Piece != nil {
		for _, m := range original.Piece.Members {
			taken[piece.AccountKey(m.SocialAccountID, m.PlatformID)] = true
		}
	}
	var jobs []job
	for _, j := range all {
		if !taken[j.target.key()] {
			jobs = append(jobs, j)
			continue
		}
		outcomes[j.index] = TargetResult{Target: j.target, Code: CodeAccountInPiece}
		if in.Progress != nil {
			in.Progress(outcomes[j.index])
		}
	}
	return jobs
}

// run writes (or copies) each job's copy, three at a time, and creates it
// unless dryRun; the outcomes come back in request order.
func (s *Service) run(ctx context.Context, original *models.Post, jobs []job, in Input, rewrite bool, snap *piece.Snapshotted) []TargetResult {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	out := make([]TargetResult, len(jobs))
	var g errgroup.Group
	g.SetLimit(maxParallel)
	for i, j := range jobs {
		g.Go(func() error {
			r := s.one(ctx, original, j, in, rewrite, snap)
			out[i] = r
			if in.Progress != nil {
				in.Progress(r)
			}
			return nil
		})
	}
	_ = g.Wait()
	return out
}

// one makes one job's copy.
func (s *Service) one(ctx context.Context, original *models.Post, j job, in Input, rewrite bool, snap *piece.Snapshotted) TargetResult {
	r := TargetResult{Target: j.target}
	if ctx.Err() != nil {
		r.Code = CodeTimeout
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, targetTimeout)
	defer cancel()

	content, postType, written, err := s.write(ctx, original, j, rewrite)
	if err != nil {
		r.fail(ctx, err)
		return r
	}
	r.Target.PostType = postType
	if in.DryRun {
		d, err := draftOf(original, j, content, postType, written)
		if err != nil {
			r.fail(ctx, err)
			return r
		}
		r.Draft = d
		return r
	}
	opts := clone.DefaultOptions(in.Actor, clone.TriggerAPI)
	opts.TargetPlatformID, opts.TargetPostType, opts.TargetSocialAccountID = j.target.PlatformID, postType, j.target.SocialAccountID
	opts.Link, opts.RefuseAccountInPiece, opts.AdaptedFromVersionID = true, true, snap.VersionID
	opts.ScheduledAt = j.at
	// Every copy records the snapshot as its base, so it may only be made
	// while the original still holds the snapshot's text.
	opts.SourceContent = &snap.Content
	if written {
		opts.ContentOverride = &content
	}
	if s.beforeCreate != nil {
		s.beforeCreate()
	}
	cr, err := s.clone.Clone(ctx, original.ID, opts)
	if err != nil {
		r.fail(ctx, err)
		return r
	}
	r.Post = cr.Post
	return r
}

// write is a job's copy and its post type: the given draft, the writer's
// copy, or the original's text as it is. written reports a text other than
// the original's own.
func (s *Service) write(ctx context.Context, original *models.Post, j job, rewrite bool) (content, postType string, written bool, err error) {
	switch {
	case j.draft != nil:
		return j.draft.Content, cmpOr(j.target.PostType, copyType(original, j.platform)), j.draft.Content != original.Content, nil
	case rewrite && j.target.PlatformID != original.PlatformID:
		// The writer checks the spending limit before each call, so a limit
		// reached mid-run fails the targets still to write.
		content, postType, err := s.writer(ctx, original.ID, j.target.PlatformID, j.target.PostType)
		if err != nil {
			return "", "", false, &writerError{err}
		}
		return content, cmpOr(postType, copyType(original, j.platform)), true, nil
	}
	// Copied as it is: a copy for the original's own platform costs nothing
	// even in a rewrite.
	return original.Content, cmpOr(j.target.PostType, copyType(original, j.platform)), false, nil
}

// copyType is the post type a word-for-word copy of original takes on p, as
// Duplicate picks it: a thread where p takes threads and the original is one
// or is too long for one post there, else the original's type when p has it,
// else p's default.
func copyType(original *models.Post, p *models.Platform) string {
	if threadsplit.TakesThreads(p) && (original.IsThread() || threadsplit.SplitsOnCopy(original, p)) {
		return models.PostTypeThread
	}
	return singleType(original, p)
}

// singleType is the single-post type a copy of original takes on p, as clone
// picks it: the original's when p has it, else p's default, never a thread.
func singleType(original *models.Post, p *models.Platform) string {
	if _, ok := p.PostTypes[original.PlatformPostType]; ok && original.PlatformPostType != models.PostTypeThread {
		return original.PlatformPostType
	}
	if _, ok := p.PostTypes["text-post"]; ok {
		return "text-post"
	}
	keys := make([]string, 0, len(p.PostTypes))
	for k := range p.PostTypes {
		if k != models.PostTypeThread {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return slices.Min(keys)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// draftOf is the draft a create would make: a thread split as clone splits
// it, with its posts.
func draftOf(original *models.Post, j job, content, postType string, written bool) (*Draft, error) {
	d := &Draft{Target: j.target, Content: content, ScheduledAt: j.at}
	d.Target.PostType = postType
	if postType != models.PostTypeThread {
		return d, nil
	}
	limit := update.ThreadLimitOf(j.platform)
	if !original.IsThread() || written {
		body, n, err := threadsplit.Body(content, limit)
		if err != nil {
			return nil, err
		}
		if n < 2 {
			// Fits one post: the copy is a single post, as clone makes it.
			d.Target.PostType = singleType(original, j.platform)
			d.Content = threadsplit.JoinBody(content)
			return d, nil
		}
		d.Content = body
	}
	d.ThreadSegments = models.ThreadSegments{}
	for _, seg := range platforms.SplitThread(d.Content, limit) {
		d.ThreadSegments = append(d.ThreadSegments, models.ThreadSegment{Content: seg.Content})
	}
	return d, nil
}

// failureCode is a failed target's code.
func failureCode(ctx context.Context, err error) string {
	if _, ok := errors.AsType[*usage.LimitExceededError](err); ok {
		return CodeUsageLimit
	}
	if _, ok := errors.AsType[*threadsplit.TooLongError](err); ok {
		return CodeThreadTooLong
	}
	switch {
	case errors.Is(err, piece.ErrAccountInPiece):
		return CodeAccountInPiece
	case errors.Is(err, piece.ErrSourceChanged):
		return CodeSourceChanged
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil:
		return CodeTimeout
	case errors.Is(err, ErrWriterUnavailable):
		return CodeWriterFailed
	}
	if _, ok := errors.AsType[*writerError](err); ok {
		return CodeWriterFailed
	}
	return CodeInternal
}

// writerError marks a failure of the writer.
type writerError struct{ err error }

func (e *writerError) Error() string { return e.err.Error() }
func (e *writerError) Unwrap() error { return e.err }
