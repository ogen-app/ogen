package overview

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/domain/campaignphase"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/calendarcheck"
	"github.com/ogen-app/ogen/src/usecase/campaigngoal"
	"github.com/ogen-app/ogen/src/usecase/settings"
)

// statusOrder is the fixed display order for the byStatus breakdown, so the
// output is deterministic and reads lifecycle-first.
var statusOrder = []models.PostStatus{
	models.PostStatusPlanned,
	models.PostStatusDraft,
	models.PostStatusReadyForPublish,
	models.PostStatusScheduled,
	models.PostStatusScheduledForManualPublish,
	models.PostStatusPublished,
	models.PostStatusNotPublished,
	models.PostStatusFailed,
}

// Service computes campaign overviews from tenant-scoped repositories.
type Service struct {
	campaigns repository.CampaignRepository
	posts     repository.PostRepository
	platforms repository.PlatformRepository
	// links and dismissals back the problems; nil dismissals leaves them
	// out.
	links      repository.PostIdeaRepository
	dismissals repository.AssistantDismissalRepository
}

// New builds a Service. The repositories carry tenant scoping, so Overview is
// safe to call in any tenant context.
func New(campaigns repository.CampaignRepository, posts repository.PostRepository, platforms repository.PlatformRepository) *Service {
	return &Service{campaigns: campaigns, posts: posts, platforms: platforms}
}

// WithProblems adds the calendar's problems to the overview, without the
// campaign's dismissed ones, and lets the overview dismiss them.
func (s *Service) WithProblems(links repository.PostIdeaRepository, dismissals repository.AssistantDismissalRepository) *Service {
	s.links, s.dismissals = links, dismissals
	return s
}

// ErrNoProblems is Dismiss on an overview without problems.
var ErrNoProblems = errors.New("campaign problems are not available")

// Dismiss dismisses a finding of the campaign by its key, so neither the
// overview nor the assistant raises it again while a check gives the same
// key.
func (s *Service) Dismiss(ctx context.Context, campaignID, key, by string) error {
	if err := s.withCampaign(ctx, campaignID); err != nil {
		return err
	}
	return s.dismissals.Dismiss(ctx, models.AssistantScopeCampaign, campaignID, key, by)
}

// Restore takes a dismissal of the campaign back, so the overview and the
// assistant raise the finding again; restoring one not dismissed is a no-op.
func (s *Service) Restore(ctx context.Context, campaignID, key string) error {
	if err := s.withCampaign(ctx, campaignID); err != nil {
		return err
	}
	_, err := s.dismissals.Restore(ctx, models.AssistantScopeCampaign, campaignID, key)
	return err
}

// Dismissal is a finding dismissed on a campaign.
type Dismissal struct {
	Key         string    `json:"key"`
	DismissedAt time.Time `json:"dismissedAt"`
	DismissedBy string    `json:"dismissedBy"`
}

// Dismissed lists the campaign's dismissed findings, the latest first, so a
// reloaded thread can tell which of its findings were dismissed since.
func (s *Service) Dismissed(ctx context.Context, campaignID string) ([]Dismissal, error) {
	if err := s.withCampaign(ctx, campaignID); err != nil {
		return nil, err
	}
	rows, err := s.dismissals.List(ctx, models.AssistantScopeCampaign, campaignID)
	if err != nil {
		return nil, fmt.Errorf("list dismissals: %w", err)
	}
	out := make([]Dismissal, len(rows))
	for i, r := range rows {
		out[i] = Dismissal{Key: r.FindingKey, DismissedAt: r.CreatedAt, DismissedBy: r.CreatedBy}
	}
	return out, nil
}

// withCampaign checks that problems can be dismissed and the campaign is
// the caller's.
func (s *Service) withCampaign(ctx context.Context, campaignID string) error {
	if s.dismissals == nil {
		return ErrNoProblems
	}
	if _, err := s.campaigns.GetByID(ctx, campaignID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("load campaign: %w", err)
	}
	return nil
}

// Overview loads the campaign (with its type + phases hydrated) and its posts,
// then computes the brief recap, per-phase post counts, and the status /
// platform / content-type distribution. Returns ErrNotFound when the campaign
// does not exist in the caller's tenant.
func (s *Service) Overview(ctx context.Context, campaignID string) (*Overview, error) {
	campaign, err := s.campaigns.GetByID(ctx, campaignID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("load campaign: %w", err)
	}

	// Only the fields buildOverview counts by, without per-post hydration.
	posts, err := s.posts.ListRowsByCampaign(ctx, campaignID,
		"id", "title", "status", "platform_id", "platform_post_type", "campaign_type_phase_id",
		"scheduled_at", "social_account_id", "used_asset_ids")
	if err != nil {
		return nil, fmt.Errorf("list posts: %w", err)
	}

	// Platform-name resolution is best-effort: on failure the byPlatform buckets
	// fall back to platform ids rather than failing the whole overview.
	names := map[string]string{}
	if platforms, perr := s.platforms.List(ctx); perr == nil {
		names = make(map[string]string, len(platforms))
		for _, p := range platforms {
			names[p.ID] = p.Name
		}
	}

	now := time.Now().UTC()
	ov := buildOverview(campaign, posts, names, now)
	ov.GeneratedAt = now
	if err := s.problems(ctx, ov, campaign, posts); err != nil {
		return nil, err
	}
	return ov, nil
}

// problems fills in the calendar's findings the campaign's thread hasn't
// dismissed.
func (s *Service) problems(ctx context.Context, ov *Overview, c *models.Campaign, posts []models.Post) error {
	ov.Problems, ov.DismissedProblems = []calendarcheck.Finding{}, []calendarcheck.Finding{}
	if s.dismissals == nil {
		return nil
	}
	var ideas map[string][]models.LinkedIdea
	if s.links != nil {
		var err error
		if ideas, err = s.links.IdeasOfCampaignPosts(ctx, c.ID); err != nil {
			return fmt.Errorf("read the posts' ideas: %w", err)
		}
	}
	dismissed, err := s.dismissals.Keys(ctx, models.AssistantScopeCampaign, c.ID)
	if err != nil {
		return fmt.Errorf("read dismissed problems: %w", err)
	}
	for _, f := range calendarcheck.Check(c, posts, ideas, ov.GeneratedAt) {
		if dismissed[f.Key] {
			ov.ProblemsDismissed++
			ov.DismissedProblems = append(ov.DismissedProblems, f)
			continue
		}
		ov.Problems = append(ov.Problems, f)
	}
	return nil
}

// buildOverview is the pure aggregation (no I/O), unit-testable with hand-built
// inputs; now places the goal's current period. GeneratedAt is stamped by the
// caller.
func buildOverview(campaign *models.Campaign, posts []models.Post, platformNames map[string]string, now time.Time) *Overview {
	typeName := campaign.CampaignTypeID
	var phaseDefs []models.CampaignTypePhase
	if campaign.CampaignType != nil {
		if campaign.CampaignType.Name != "" {
			typeName = campaign.CampaignType.Name
		}
		phaseDefs = campaign.CampaignType.Phases
	}

	knownPhase := make(map[string]bool, len(phaseDefs))
	for _, ph := range phaseDefs {
		knownPhase[ph.ID] = true
	}

	var (
		phaseCount    = map[string]int{}
		statusCount   = map[models.PostStatus]int{}
		platformCount = map[string]int{}
		typeCount     = map[string]int{}
		unassigned    int
	)
	for _, p := range posts {
		if p.CampaignTypePhaseID != nil && knownPhase[*p.CampaignTypePhaseID] {
			phaseCount[*p.CampaignTypePhaseID]++
		} else {
			unassigned++
		}
		statusCount[p.Status]++
		platformCount[p.PlatformID]++
		typeCount[p.PlatformPostType]++
	}

	// Each phase's effective window from the campaign's phase plan.
	windows, _ := campaignphase.Resolve(campaign)
	windowByPhase := make(map[string]campaignphase.Window, len(windows))
	for _, w := range windows {
		windowByPhase[w.Phase.ID] = w
	}

	phases := make([]PhaseInfo, 0, len(phaseDefs))
	for _, ph := range phaseDefs {
		info := PhaseInfo{
			ID:        ph.ID,
			Sequence:  ph.Sequence,
			Name:      ph.Name,
			Purpose:   ph.Purpose,
			PostCount: phaseCount[ph.ID],
		}
		if w, ok := windowByPhase[ph.ID]; ok {
			info.StartDate, info.EndDate = w.Dates()
		}
		phases = append(phases, info)
	}

	return &Overview{
		CampaignID: campaign.ID,
		Name:       campaign.Name,
		Status:     string(campaign.Status),
		Type:       typeName,
		Language:   campaign.Language,
		Brief: Brief{
			Description:    campaign.Description,
			TargetPersona:  campaign.TargetPersona,
			KeyMessages:    campaign.KeyMessages,
			ToneGuidelines: campaign.ToneGuidelines,
		},
		Phases:     phases,
		TotalPosts: len(posts),
		Distribution: Distribution{
			UnassignedPhasePostCount: unassigned,
			ByStatus:                 statusBuckets(statusCount),
			ByPlatform:               platformBuckets(platformCount, platformNames),
			ByContentType:            slugBuckets(typeCount),
		},
		Goal: buildGoalProgress(campaign, posts, now),
	}
}

// buildGoalProgress computes the goal recap: per-period buckets of
// committed posts (scheduled/published, keyed by scheduled_at) against the
// per-period target, plus overall reached/percent, a trailing streak and the
// period now falls in. A campaign with no end date is measured from its
// start through the current period, which its reached/percent describe.
// Returns nil when the campaign has no positive per-period target.
func buildGoalProgress(campaign *models.Campaign, posts []models.Post, now time.Time) *GoalProgress {
	if campaign.EstimatedPostCount == nil || *campaign.EstimatedPostCount <= 0 {
		return nil
	}
	perPeriod := *campaign.EstimatedPostCount
	cadence := campaign.GoalCadence

	loc, err := settings.ResolveTimezone(campaign.Timezone)
	if err != nil || loc == nil {
		loc = time.UTC
	}

	gp := &GoalProgress{
		Cadence:        cadence,
		PostsPerPeriod: perPeriod,
		OpenEnded:      campaignphase.OpenEnded(campaign),
		PublishedTotal: countPublished(posts),
	}
	var windows []campaigngoal.Window
	if gp.OpenEnded {
		windows = campaigngoal.Through(cadence, *campaign.StartDate, now, loc)
	} else {
		windows = campaigngoal.Windows(cadence, campaign.StartDate, campaign.EndDate, loc)
		gp.Periods = new(campaigngoal.Periods(cadence, campaign.StartDate, campaign.EndDate, loc))
		gp.TotalTarget = new(campaigngoal.EffectiveCount(campaign.EstimatedPostCount, cadence, campaign.StartDate, campaign.EndDate, loc))
	}
	// Before an open-ended campaign starts nothing is achieved yet; the
	// no-windows fallback is for a campaign without dates.
	var achieved []int
	var total int
	if !gp.OpenEnded || len(windows) > 0 {
		achieved, total = countByWindow(posts, windows, loc)
	}
	gp.TotalAchieved = total
	if len(windows) > 0 {
		gp.Buckets = goalBuckets(windows, achieved, perPeriod)
		gp.Streak = trailingStreak(gp.Buckets)
	}
	gp.Current = currentPeriod(windows, posts, perPeriod, now, loc)
	switch {
	case gp.OpenEnded && gp.Current != nil:
		gp.Reached = gp.Current.Reached
		gp.Percent = goalPercent(gp.Current.Published+gp.Current.Scheduled, perPeriod)
	case gp.TotalTarget != nil && *gp.TotalTarget > 0:
		gp.Reached = total >= *gp.TotalTarget
		gp.Percent = goalPercent(total, *gp.TotalTarget)
	}
	return gp
}

// currentPeriod is the goal period holding now, its committed posts split
// into published and scheduled; nil when now is in none of the windows.
func currentPeriod(windows []campaigngoal.Window, posts []models.Post, perPeriod int, now time.Time, loc *time.Location) *GoalPeriod {
	i := slices.IndexFunc(windows, func(w campaigngoal.Window) bool { return inWindow(w, now, loc) })
	if i < 0 {
		return nil
	}
	w := windows[i]
	cur := &GoalPeriod{Index: i + 1, Label: w.Label, Start: w.Start, End: w.End, Target: perPeriod}
	for _, p := range posts {
		if !isCommitted(p.Status) || p.ScheduledAt == nil || !inWindow(w, *p.ScheduledAt, loc) {
			continue
		}
		if p.Status == models.PostStatusPublished {
			cur.Published++
		} else {
			cur.Scheduled++
		}
	}
	cur.Reached = cur.Published+cur.Scheduled >= perPeriod
	return cur
}

// inWindow reports whether t falls in the half-open window, read in loc.
func inWindow(w campaigngoal.Window, t time.Time, loc *time.Location) bool {
	at := t.In(loc)
	return !at.Before(w.Start) && at.Before(w.End)
}

// countPublished counts the published posts.
func countPublished(posts []models.Post) int {
	n := 0
	for _, p := range posts {
		if p.Status == models.PostStatusPublished {
			n++
		}
	}
	return n
}

// countByWindow counts committed, dated posts per window and in total.
// With no windows (missing/invalid campaign dates) every committed, dated
// post counts toward the total; otherwise only posts inside a window do.
func countByWindow(posts []models.Post, windows []campaigngoal.Window, loc *time.Location) (achieved []int, total int) {
	achieved = make([]int, len(windows))
	for _, p := range posts {
		if !isCommitted(p.Status) || p.ScheduledAt == nil {
			continue
		}
		if len(windows) == 0 {
			total++
			continue
		}
		if i := slices.IndexFunc(windows, func(w campaigngoal.Window) bool {
			return inWindow(w, *p.ScheduledAt, loc)
		}); i >= 0 {
			achieved[i]++
			total++
		}
	}
	return achieved, total
}

func goalBuckets(windows []campaigngoal.Window, achieved []int, perPeriod int) []GoalBucket {
	buckets := make([]GoalBucket, len(windows))
	for i, w := range windows {
		buckets[i] = GoalBucket{
			Index:    i + 1,
			Label:    w.Label,
			Start:    w.Start,
			End:      w.End,
			Target:   perPeriod,
			Achieved: achieved[i],
			Reached:  achieved[i] >= perPeriod,
		}
	}
	return buckets
}

// trailingStreak counts consecutive reached periods back from the last.
func trailingStreak(buckets []GoalBucket) int {
	streak := 0
	for i := len(buckets) - 1; i >= 0 && buckets[i].Reached; i-- {
		streak++
	}
	return streak
}

// goalPercent is achieved as a rounded percentage of target, capped at 100.
func goalPercent(achieved, target int) int {
	return min(int(math.Round(100*float64(achieved)/float64(target))), 100)
}

// isCommitted reports whether a post counts toward goal progress: it is
// scheduled (either publish mode) or already published.
func isCommitted(s models.PostStatus) bool {
	switch s {
	case models.PostStatusScheduled, models.PostStatusScheduledForManualPublish, models.PostStatusPublished:
		return true
	default:
		return false
	}
}

// statusBuckets emits non-zero statuses in the fixed lifecycle order.
func statusBuckets(counts map[models.PostStatus]int) []Bucket {
	out := make([]Bucket, 0, len(counts))
	for _, st := range statusOrder {
		if n := counts[st]; n > 0 {
			out = append(out, Bucket{Key: string(st), Label: string(st), Count: n})
		}
	}
	return out
}

// platformBuckets resolves ids to names (empty id → "None", unknown id → the id)
// and orders by count desc, then label asc.
func platformBuckets(counts map[string]int, names map[string]string) []Bucket {
	out := make([]Bucket, 0, len(counts))
	for id, n := range counts {
		label := names[id]
		switch {
		case id == "":
			label = "None"
		case label == "":
			label = id
		}
		out = append(out, Bucket{Key: id, Label: label, Count: n})
	}
	sortBuckets(out)
	return out
}

// slugBuckets orders content-type slugs by count desc, then slug asc (empty
// slug → "None").
func slugBuckets(counts map[string]int) []Bucket {
	out := make([]Bucket, 0, len(counts))
	for slug, n := range counts {
		label := slug
		if slug == "" {
			label = "None"
		}
		out = append(out, Bucket{Key: slug, Label: label, Count: n})
	}
	sortBuckets(out)
	return out
}

// sortBuckets applies the deterministic count-desc, label-asc order.
func sortBuckets(b []Bucket) {
	slices.SortStableFunc(b, func(x, y Bucket) int {
		if c := cmp.Compare(y.Count, x.Count); c != 0 {
			return c
		}
		return cmp.Compare(x.Label, y.Label)
	})
}
