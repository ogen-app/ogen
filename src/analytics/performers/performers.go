// Package performers assembles the "performers and outliers" board:
// it ranks a window's posts, scores each against the account's typical post for
// its platform and age, splits them into Best/Worst lists, and emits
// deterministic (no-AI) insights. Build is a pure function over already-fetched
// data (in-window candidates + per-(platform,post,age) baseline samples) so it
// is fully unit-testable without a database.
//
// "Against your typical" is age-adjusted per platform: a post's metric divided
// by the median metric its platform's posts had at the same age. That is why a
// young, lower-reach post can outrank an older, higher-reach one. When a
// platform has too little history the multiplier is nil (baseline
// "insufficient_history") and the post is ranked by its raw metric instead.
//
// The baseline curve is computed here at read time from the snapshot history
// (bounded per-tenant volume); the repository method that supplies the samples
// is the seam where a TimescaleDB continuous aggregate can replace the raw scan
// if volume ever grows. See the PRD "Storage foundation update" and §10.
package performers

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/analytics/insights"
)

// Rank bases (the "By …" selector).
const (
	ByAgainstTypical = "against_typical"
	ByReach          = "reach"
	ByEngagementRate = "engagement_rate"
	ByInteractions   = "interactions"
)

// Tunables (constants for now, mirroring the insights thresholds; promote to
// config if operators need to tune them).
const (
	DefaultLimit         = 5
	MaxLimit             = 20
	DefaultFreshnessDays = 3   // reach_still_accruing when age < this
	baselineMinPosts     = 3   // per-platform posts needed for a multiplier
	dirUpper             = 1.2 // >= → "above" (green)
	dirLower             = 0.8 // <= → "below" (red)
	sampleSizeCaveat     = 12  // total posts below this → sample_size insight
	maxInsights          = 3
)

// Why a row has no against_typical.
const (
	// BaselineInsufficient: its platform has too little history.
	BaselineInsufficient = "insufficient_history"
	// BaselineNoReach: scored on engagement rate, the post reached no one,
	// so it has no rate to compare.
	BaselineNoReach = "no_reach"
)

const baselineInsufficient = BaselineInsufficient

// ValidBy reports whether a rank basis is supported.
func ValidBy(by string) bool {
	switch by {
	case ByAgainstTypical, ByReach, ByEngagementRate, ByInteractions:
		return true
	}
	return false
}

// Account is the display block for a post's owning social account.
type Account struct {
	ID          string `json:"id,omitempty"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	AvatarURL   string `json:"avatar_url,omitempty"`
}

// Candidate is one in-window post with its current metrics + display fields.
type Candidate struct {
	PostID          string
	PublisherPostID string
	Title           string
	Platform        string
	Account         Account
	Reach           int
	Impressions     int
	Likes           int
	Comments        int
	Shares          int
	EngagementRate  float64
	PublishedAt     time.Time
	AgeDays         int
}

// Interactions is the CON-237/238 interactions definition.
func (c Candidate) Interactions() int { return c.Likes + c.Comments + c.Shares }

// Sample is one historical (platform, post, age-day) observation used to build
// the per-platform expected-at-age curve. Reach/Interactions are the max seen
// within that age-day (both monotonic).
type Sample struct {
	Platform     string
	PostID       string
	AgeDay       int
	Reach        int
	Interactions int
}

// Options parameterises the assembly.
type Options struct {
	By            string
	Limit         int
	FreshnessDays int
}

// Metrics is the per-row metric block.
type Metrics struct {
	Impressions int `json:"impressions"`
	Likes       int `json:"likes"`
	Comments    int `json:"comments"`
	Shares      int `json:"shares"`
	// EngagementRate is interactions (likes + comments + shares) ÷ reach, a
	// fraction: 0.031 is 3.1%.
	EngagementRate float64 `json:"engagement_rate"`
}

// Row is one entry in the Best/Worst list.
type Row struct {
	PostID             string    `json:"post_id"`
	PublisherPostID    string    `json:"publisher_post_id"`
	Title              string    `json:"title"`
	Platform           string    `json:"platform"`
	Account            Account   `json:"account"`
	Reach              int       `json:"reach"`
	ReachStillAccruing bool      `json:"reach_still_accruing"`
	PeriodShare        float64   `json:"period_share"`
	Metrics            Metrics   `json:"metrics"`
	AgainstTypical     *float64  `json:"against_typical"`
	Direction          string    `json:"direction,omitempty"`
	Baseline           string    `json:"baseline,omitempty"`
	PublishedAt        time.Time `json:"published_at"`
	AgeDays            int       `json:"age_days"`

	// rawMultiplier is the unrounded against_typical value kept for stable
	// sorting (AgainstTypical exposes the rounded value). Unexported → not
	// serialized.
	rawMultiplier *float64
}

// Multiple is the unrounded against_typical, for comparing rows; nil with it.
func (r Row) Multiple() *float64 { return r.rawMultiplier }

// Result is the assembled board.
type Result struct {
	By         string             `json:"by"`
	TotalPosts int                `json:"total_posts"`
	Best       []Row              `json:"best"`
	Worst      []Row              `json:"worst"`
	Insights   []insights.Insight `json:"insights"`
}

// Build ranks the candidates, scores them against the per-platform curve, splits
// Best/Worst, and adds insights.
func Build(candidates []Candidate, samples []Sample, opts Options) Result {
	by := opts.By
	if !ValidBy(by) {
		by = ByAgainstTypical
	}
	k := opts.Limit
	if k <= 0 {
		k = DefaultLimit
	}
	if k > MaxLimit {
		k = MaxLimit
	}
	fresh := opts.FreshnessDays
	if fresh <= 0 {
		fresh = DefaultFreshnessDays
	}

	rows := score(candidates, samples, by, fresh)

	sortRows(rows, by)

	best, worst := partition(rows, k)

	return Result{
		By:         by,
		TotalPosts: len(rows),
		Best:       best,
		Worst:      worst,
		Insights:   buildInsights(rows, len(candidates)),
	}
}

// Score scores each candidate against its platform's typical post at the
// same age on basis by, in candidate order, without ranking. A row's
// against_typical is nil, with Baseline saying why, when its platform has
// too little history or, on the engagement-rate basis, the post reached no
// one.
func Score(candidates []Candidate, samples []Sample, by string) []Row {
	if !ValidBy(by) {
		by = ByAgainstTypical
	}
	return score(candidates, samples, by, DefaultFreshnessDays)
}

func score(candidates []Candidate, samples []Sample, by string, fresh int) []Row {
	metric := multiplierMetric(by)
	curve := buildCurve(samples)

	var totalReach int
	for _, c := range candidates {
		totalReach += c.Reach
	}

	rows := make([]Row, len(candidates))
	for i, c := range candidates {
		row := Row{
			PostID:             c.PostID,
			PublisherPostID:    c.PublisherPostID,
			Title:              c.Title,
			Platform:           c.Platform,
			Account:            c.Account,
			Reach:              c.Reach,
			ReachStillAccruing: c.AgeDays < fresh,
			PeriodShare:        round4(shareOf(c.Reach, totalReach)),
			Metrics: Metrics{
				Impressions:    c.Impressions,
				Likes:          c.Likes,
				Comments:       c.Comments,
				Shares:         c.Shares,
				EngagementRate: c.EngagementRate,
			},
			PublishedAt: c.PublishedAt,
			AgeDays:     c.AgeDays,
		}
		switch mult, ok := curve.multiplier(c.Platform, c.AgeDays, metric, candidateMetric(c, metric)); {
		case metric == ByEngagementRate && c.Reach <= 0:
			row.Baseline = BaselineNoReach
		case ok:
			raw := mult
			m := round2(mult)
			row.AgainstTypical = &m
			row.rawMultiplier = &raw
			row.Direction = Direction(mult)
		default:
			row.Baseline = baselineInsufficient
		}
		rows[i] = row
	}
	return rows
}

// partition takes the top k and the bottom k (non-overlapping, weakest-first for
// worst) from rows already sorted best-first.
func partition(rows []Row, k int) (best, worst []Row) {
	n := len(rows)
	nb := min(k, n)
	best = append([]Row(nil), rows[:nb]...)
	nw := min(k, n-nb)
	if nw > 0 {
		tail := rows[n-nw:]
		worst = make([]Row, nw)
		for i := range tail { // reverse → weakest first
			worst[i] = tail[nw-1-i]
		}
	}
	return best, worst
}

func sortRows(rows []Row, by string) {
	slices.SortStableFunc(rows, func(x, y Row) int {
		if c := cmp.Compare(rankKey(y, by), rankKey(x, by)); c != 0 { // descending
			return c
		}
		if c := cmp.Compare(y.Reach, x.Reach); c != 0 {
			return c
		}
		return y.PublishedAt.Compare(x.PublishedAt)
	})
}

// rankKey is the sort value for a row under the given basis. A nil multiplier
// sorts to the bottom under against_typical.
func rankKey(r Row, by string) float64 {
	switch by {
	case ByReach:
		return float64(r.Reach)
	case ByEngagementRate:
		return r.Metrics.EngagementRate
	case ByInteractions:
		return float64(r.Metrics.Likes + r.Metrics.Comments + r.Metrics.Shares)
	default: // against_typical — sort on the raw (unrounded) multiplier so the
		// reach tie-breaker only fires on genuine ties, not rounding collisions.
		if r.rawMultiplier == nil {
			return math.Inf(-1)
		}
		return *r.rawMultiplier
	}
}

func multiplierMetric(by string) string {
	if by == ByReach || by == ByEngagementRate || by == ByInteractions {
		return by
	}
	return ByReach // against_typical → reach headline
}

func candidateMetric(c Candidate, metric string) float64 {
	switch metric {
	case ByInteractions:
		return float64(c.Interactions())
	case ByEngagementRate:
		return c.EngagementRate
	default:
		return float64(c.Reach)
	}
}

// Direction is how a multiple compares with the usual: "above" at 1.2 or
// more, "below" at 0.8 or less, "typical" between.
func Direction(mult float64) string {
	switch {
	case mult >= dirUpper:
		return "above"
	case mult <= dirLower:
		return "below"
	default:
		return "typical"
	}
}

func shareOf(reach, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(reach) / float64(total)
}

func round2(f float64) float64 { return math.Round(f*100) / 100 }
func round4(f float64) float64 { return math.Round(f*10000) / 10000 }

// insightRule inspects the ranked rows and reports one insight when it fires.
type insightRule func(sorted []Row, total int) (insights.Insight, bool)

// insightRules run in order; the first maxInsights that fire are kept.
var insightRules = []insightRule{
	rankDivergenceInsight,
	sampleSizeInsight,
	platformSkewInsight,
	spreadInsight,
	freshStandoutInsight,
}

func buildInsights(sorted []Row, total int) []insights.Insight {
	out := []insights.Insight{}
	for _, rule := range insightRules {
		if len(out) == maxInsights {
			break
		}
		if in, ok := rule(sorted, total); ok {
			out = append(out, in)
		}
	}
	return out
}

// rankDivergenceInsight fires when the best post by engagement rate is not
// the best by reach.
func rankDivergenceInsight(sorted []Row, _ int) (insights.Insight, bool) {
	if len(sorted) < 2 {
		return insights.Insight{}, false
	}
	byReach := slices.Clone(sorted)
	slices.SortStableFunc(byReach, func(a, b Row) int { return cmp.Compare(b.Reach, a.Reach) })
	bestEng := slices.MaxFunc(sorted, func(a, b Row) int {
		return cmp.Compare(a.Metrics.EngagementRate, b.Metrics.EngagementRate)
	})
	if bestEng.PostID == byReach[0].PostID {
		return insights.Insight{}, false
	}
	rank := max(slices.IndexFunc(byReach, func(r Row) bool { return r.PostID == bestEng.PostID }), 0) + 1
	return insights.Insight{
		ID:       "rank_divergence",
		Severity: insights.Info,
		Text:     fmt.Sprintf("The best post by engagement rate is only the %s biggest by reach — it reached a smaller, already-following audience, which is why it converted and didn't travel.", ordinal(rank)),
	}, true
}

func sampleSizeInsight(_ []Row, total int) (insights.Insight, bool) {
	if total <= 0 || total >= sampleSizeCaveat {
		return insights.Insight{}, false
	}
	return insights.Insight{
		ID:       "sample_size",
		Severity: insights.Note,
		Text:     fmt.Sprintf("%s posts this period — enough to notice, not enough to call it a rule.", cap1(numberWord(total))),
	}, true
}

// platformSkewInsight fires when the top posts (up to three, at least two)
// all come from one platform.
func platformSkewInsight(sorted []Row, _ int) (insights.Insight, bool) {
	topN := min(3, len(sorted))
	if topN < 2 {
		return insights.Insight{}, false
	}
	p := sorted[0].Platform
	if slices.ContainsFunc(sorted[:topN], func(r Row) bool { return r.Platform != p }) {
		return insights.Insight{}, false
	}
	return insights.Insight{
		ID:       "platform_skew",
		Severity: insights.Note,
		Text:     fmt.Sprintf("Your top %d all came from %s.", topN, titleCase(p)),
	}, true
}

// spreadInsight fires when the against-typical multipliers span both the
// above and below bands.
func spreadInsight(sorted []Row, _ int) (insights.Insight, bool) {
	var mults []float64
	for _, r := range sorted {
		if r.AgainstTypical != nil {
			mults = append(mults, *r.AgainstTypical)
		}
	}
	if len(mults) == 0 {
		return insights.Insight{}, false
	}
	lo, hi := slices.Min(mults), slices.Max(mults)
	if hi < dirUpper || lo > dirLower {
		return insights.Insight{}, false
	}
	return insights.Insight{
		ID:       "spread",
		Severity: insights.Note,
		Text:     fmt.Sprintf("Your posts ranged from %.1f× to %.1f× typical — a high-variance period.", lo, hi),
	}, true
}

// freshStandoutInsight fires for the first still-accruing post that already
// beats the typical band.
func freshStandoutInsight(sorted []Row, _ int) (insights.Insight, bool) {
	i := slices.IndexFunc(sorted, func(r Row) bool {
		return r.ReachStillAccruing && r.AgainstTypical != nil && *r.AgainstTypical >= dirUpper
	})
	if i < 0 {
		return insights.Insight{}, false
	}
	r := sorted[i]
	return insights.Insight{
		ID:       "fresh_standout",
		Severity: insights.Info,
		Text:     fmt.Sprintf("%q is only %d days old and already outperforming your typical.", r.Title, r.AgeDays),
	}, true
}
