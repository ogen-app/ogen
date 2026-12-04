// Package poststat assembles the CON-250 per-post statistics drill-down: the
// post header, six metric cards scored against the account's typical post at the
// same age (a per-metric p25/p50/p75 "usual range" band plus an against-typical
// multiplier), the per-metric running-total series since publishing with the
// usual range at each age behind it, the post's and the workspace's half-life,
// and a deterministic narrative wired to the CON-239 lifespan. Build is a pure function
// over already-fetched data (the post's current metrics + its snapshot
// trajectory + the per-platform baseline samples + the shared lifespan) so it is
// fully unit-testable without a database.
//
// It is the per-post counterpart to the CON-238 ranked board: same age-adjusted
// per-platform baseline, but the band reads p25/p75 so a large multiplier on a
// wide-spread metric (saves) can still read "typical", while a smaller multiplier
// on a tight-spread metric (reach) reads "above". The series spans
// [published_at, now] — there is no window parameter.
package poststat

import (
	"fmt"
	"math"
	"time"

	"github.com/ogen-app/ogen/src/analytics/insights"
)

// metricOrder is the fixed six-card order.
var metricOrder = []string{
	MetricReach, MetricImpressions, MetricInteractions,
	MetricEngagementRate, MetricSaves, MetricClicks,
}

const (
	stateReady            = "ready"
	stateAwaitingPlatform = "awaiting_platform"
	baselineInsufficient  = "insufficient_history"
	maxSeriesPoints       = 60
	// maxTypicalDays caps the usual-range series at the snapshot retention: the
	// baseline has no sample older than this.
	maxTypicalDays = 90
)

// Account is the display block for the post's owning social account.
type Account struct {
	ID          string `json:"id,omitempty"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	AvatarURL   string `json:"avatar_url,omitempty"`
}

// CampaignRef is the post's campaign, best-effort (nil when unknown/deleted).
type CampaignRef struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

// PostHeader is the composed "The post" block.
type PostHeader struct {
	PostID          string       `json:"post_id"`
	PublisherPostID string       `json:"publisher_post_id"`
	Title           string       `json:"title"`
	MediaFormat     string       `json:"media_format"`
	Platform        string       `json:"platform"`
	Account         Account      `json:"account"`
	PublishedAt     time.Time    `json:"published_at"`
	AgeHours        int          `json:"age_hours"`
	Campaign        *CampaignRef `json:"campaign"`
	OpenURL         string       `json:"open_url,omitempty"`
}

// Card is one metric tile: the current value, the against-typical multiplier +
// its percentage form, the usual-range band and the usual range itself.
// AgainstTypical/DeltaPct/Typical are nil (and Baseline = "insufficient_history")
// when the platform baseline is too thin.
type Card struct {
	Metric         string     `json:"metric"`
	Value          float64    `json:"value"`
	AgainstTypical *float64   `json:"against_typical"`
	DeltaPct       *float64   `json:"delta_pct"`
	Band           string     `json:"band,omitempty"`
	Baseline       string     `json:"baseline,omitempty"`
	Typical        *Quartiles `json:"typical,omitempty"`
}

// Quartiles is the usual range (p25/p50/p75) of the platform's posts at one age,
// in the card's unit (engagement rate as a fraction).
type Quartiles struct {
	P25 float64 `json:"p25"`
	P50 float64 `json:"p50"`
	P75 float64 `json:"p75"`
}

// TypicalPoint is the usual range at one age on a metric's typical series.
type TypicalPoint struct {
	AgeHours int     `json:"age_hours"`
	P25      float64 `json:"p25"`
	P50      float64 `json:"p50"`
	P75      float64 `json:"p75"`
}

// LifespanOut is the pace read-out: this post's reach half-life so far and the
// workspace's half-life / settling time. Each field is nil when unknown.
type LifespanOut struct {
	HalfLifeHours        *int `json:"half_life_hours"`
	TypicalHalfLifeHours *int `json:"typical_half_life_hours"`
	TypicalSettledHours  *int `json:"typical_settled_hours"`
	SettledPosts         *int `json:"settled_posts"`
}

// SeriesPoint is one point on a metric's running-total-since-publish line.
type SeriesPoint struct {
	AgeHours int     `json:"age_hours"`
	Value    float64 `json:"value"`
}

// Overview is the "Performance overview" section.
type Overview struct {
	State       string             `json:"state"` // ready | awaiting_platform
	WindowLabel string             `json:"window_label"`
	Cards       []Card             `json:"cards"`
	Narrative   []insights.Insight `json:"narrative"`
}

// Response is the assembled per-post payload.
type Response struct {
	UpdatedAt     time.Time                `json:"updated_at"`
	StillCounting bool                     `json:"still_counting"`
	Post          PostHeader               `json:"post"`
	Overview      Overview                 `json:"overview"`
	Series        map[string][]SeriesPoint `json:"series"`
	// TypicalSeries is the usual range at each age per metric, drawn behind the
	// post's line. Day resolution: the baseline samples are per age-day.
	TypicalSeries map[string][]TypicalPoint `json:"typical_series"`
	Lifespan      LifespanOut               `json:"lifespan"`
}

// Metrics is a post's metric values at a point in time.
type Metrics struct {
	Reach          int
	Impressions    int
	Interactions   int
	Saves          int
	Clicks         int
	EngagementRate float64
}

// Snapshot is one point on the post's own trajectory (age since publish + the
// metric values at that point).
type Snapshot struct {
	AgeHours int
	Metrics
}

// Lifespan carries the shared CON-239 maturity signals; nil when the workspace
// has too little settled history to have a curve.
type Lifespan struct {
	T50Hours     int
	T95Hours     int
	SettledPosts int
}

// Inputs is everything Build needs, already fetched and tenant-scoped.
type Inputs struct {
	Now       time.Time
	UpdatedAt time.Time
	Header    PostHeader
	Age       time.Duration
	Platform  string
	Current   *Metrics // nil → the platform hasn't reported yet (awaiting_platform)
	Samples   []AgeSample
	Snapshots []Snapshot
	Lifespan  *Lifespan
}

// Build assembles the per-post response.
func Build(in Inputs) Response {
	ageHours := int(in.Age.Hours())
	header := in.Header
	header.AgeHours = ageHours

	resp := Response{
		UpdatedAt:     in.UpdatedAt,
		Post:          header,
		Series:        map[string][]SeriesPoint{},
		TypicalSeries: map[string][]TypicalPoint{},
		Lifespan:      workspaceLifespan(in.Lifespan),
	}

	label := windowLabel(in.Age)

	// still_counting: below the maturity cutoff every figure is a floor. With no
	// lifespan yet, a live post is treated as still counting.
	resp.StillCounting = true
	if in.Lifespan != nil && in.Lifespan.T95Hours > 0 {
		resp.StillCounting = ageHours < in.Lifespan.T95Hours
	}

	// Awaiting-platform: the post is out but the refresh hasn't recorded a row.
	// With no figure yet there is nothing settled, whatever the post's age; the
	// workspace's lifespan is still reported.
	if in.Current == nil {
		resp.StillCounting = true
		resp.Overview = Overview{
			State:       stateAwaitingPlatform,
			WindowLabel: label,
			Cards:       []Card{},
			Narrative:   []insights.Insight{},
		}
		return resp
	}

	curve := buildBandCurve(in.Samples)
	ageDay := ageHours / 24

	cards := make([]Card, 0, len(metricOrder))
	reachBand, reachBandKnown := "", false
	for _, m := range metricOrder {
		val := metricValue(*in.Current, m)
		card := Card{Metric: m, Value: displayValue(m, val)}
		if mult, band, q, ok := curve.evaluate(in.Platform, ageDay, m, val); ok {
			card.AgainstTypical = new(round2(mult))
			card.DeltaPct = new(round1((mult - 1) * 100))
			card.Band = band
			card.Typical = new(displayQuartiles(m, q))
			if m == MetricReach {
				reachBand, reachBandKnown = band, true
			}
		} else {
			card.Baseline = baselineInsufficient
		}
		cards = append(cards, card)
	}

	resp.Overview = Overview{
		State:       stateReady,
		WindowLabel: label,
		Cards:       cards,
		Narrative:   buildNarrative(reachBand, reachBandKnown, label, in.Lifespan),
	}
	resp.Series = buildSeries(in.Snapshots)
	resp.TypicalSeries = buildTypicalSeries(curve, in.Platform, ageHours)
	resp.Lifespan.HalfLifeHours = postHalfLife(in.Snapshots, *in.Current)
	return resp
}

// buildTypicalSeries builds the usual range per metric from publish to the
// post's current age. A day's samples are the max seen within that age-day, so
// day d describes the end of the day (age (d+1)×24); the last point sits at the
// post's age and uses the same day as the cards, so it equals cards[].typical.
// A metric whose card has no usual range is omitted, so the chart never shows a
// range the card calls insufficient; earlier days without one are skipped, not
// filled in. Flow metrics are anchored at (0, 0); engagement rate, a ratio, is
// not.
func buildTypicalSeries(curve bandCurve, platform string, ageHours int) map[string][]TypicalPoint {
	out := map[string][]TypicalPoint{}
	if ageHours <= 0 {
		return out
	}
	ageDay := ageHours / 24
	for _, m := range metricOrder {
		last, ok := curve.typicalAt(platform, ageDay, m)
		if !ok {
			continue
		}
		var pts []TypicalPoint
		if m != MetricEngagementRate {
			pts = append(pts, TypicalPoint{})
		}
		for d := range min(ageDay, maxTypicalDays) {
			end := (d + 1) * 24
			if end >= ageHours {
				break
			}
			if q, ok := curve.typicalAt(platform, d, m); ok {
				pts = append(pts, typicalPoint(m, end, q))
			}
		}
		out[m] = append(pts, typicalPoint(m, ageHours, last))
	}
	return out
}

func typicalPoint(metric string, ageHours int, q Quartiles) TypicalPoint {
	q = displayQuartiles(metric, q)
	return TypicalPoint{AgeHours: ageHours, P25: q.P25, P50: q.P50, P75: q.P75}
}

func displayQuartiles(metric string, q Quartiles) Quartiles {
	return Quartiles{
		P25: displayValue(metric, q.P25),
		P50: displayValue(metric, q.P50),
		P75: displayValue(metric, q.P75),
	}
}

// workspaceLifespan copies the workspace's half-life and settling time; all nil
// when the workspace has no lifespan yet. The post's own half-life is set by
// Build once the post has metrics.
func workspaceLifespan(life *Lifespan) LifespanOut {
	if life == nil {
		return LifespanOut{}
	}
	return LifespanOut{
		TypicalHalfLifeHours: new(life.T50Hours),
		TypicalSettledHours:  new(life.T95Hours),
		SettledPosts:         new(life.SettledPosts),
	}
}

// postHalfLife is the age of the first snapshot that holds at least half of the
// post's current reach, so a later downward revision doesn't move it. nil with
// no reach or fewer than two snapshots: one point has no shape to read.
func postHalfLife(snaps []Snapshot, current Metrics) *int {
	if current.Reach <= 0 || len(snaps) < 2 {
		return nil
	}
	for _, s := range snaps {
		if s.Reach*2 >= current.Reach {
			return new(max(s.AgeHours, 0))
		}
	}
	return nil
}

// buildSeries builds a running-total-since-publish line per metric, anchored at
// (0, 0), ending on the latest value. The metrics are cumulative totals already,
// so each snapshot's value is the running total at its age.
func buildSeries(snaps []Snapshot) map[string][]SeriesPoint {
	out := make(map[string][]SeriesPoint, len(metricOrder))
	for _, m := range metricOrder {
		pts := make([]SeriesPoint, 0, len(snaps)+1)
		for _, s := range snaps {
			age := max(s.AgeHours, 0)
			pts = append(pts, SeriesPoint{AgeHours: age, Value: displayValue(m, metricValue(s.Metrics, m))})
		}
		if len(pts) == 0 || pts[0].AgeHours > 0 {
			pts = append([]SeriesPoint{{AgeHours: 0, Value: 0}}, pts...)
		}
		out[m] = downsample(pts, maxSeriesPoints)
	}
	return out
}

// downsample keeps at most max points (the last is always kept), striding
// through the rest. The change-only snapshots are already sparse, so this only
// bites for a very long-lived post.
func downsample(pts []SeriesPoint, max int) []SeriesPoint {
	n := len(pts)
	if n <= max || max < 2 {
		return pts
	}
	budget := max - 1
	step := (n - 1 + budget - 1) / budget // ceil((n-1)/budget)
	if step < 1 {
		step = 1
	}
	out := make([]SeriesPoint, 0, max)
	for i := 0; i < n-1; i += step {
		out = append(out, pts[i])
	}
	return append(out, pts[n-1])
}

func buildNarrative(reachBand string, known bool, label string, life *Lifespan) []insights.Insight {
	out := []insights.Insight{}
	if known {
		var lead string
		switch reachBand {
		case "above":
			lead = fmt.Sprintf("Well ahead of where your posts usually are %s in.", label)
		case "below":
			lead = fmt.Sprintf("Behind where your posts usually are %s in.", label)
		default:
			lead = fmt.Sprintf("About where your posts usually are %s in.", label)
		}
		if life != nil && life.T50Hours > 0 {
			lead += fmt.Sprintf(" Half of what a post of yours earns arrives in its first %s.", hoursPhrase(life.T50Hours))
		}
		out = append(out, insights.Insight{ID: "pace", Severity: insights.Info, Text: lead})
	}
	if life != nil && life.SettledPosts > 0 {
		out = append(out, insights.Insight{
			ID:       "half_life",
			Severity: insights.Note,
			Text:     fmt.Sprintf("Half-life measured across %d finished posts.", life.SettledPosts),
		})
	}
	return out
}

func metricValue(m Metrics, metric string) float64 {
	switch metric {
	case MetricImpressions:
		return float64(m.Impressions)
	case MetricInteractions:
		return float64(m.Interactions)
	case MetricEngagementRate:
		return m.EngagementRate
	case MetricSaves:
		return float64(m.Saves)
	case MetricClicks:
		return float64(m.Clicks)
	default:
		return float64(m.Reach)
	}
}

// displayValue rounds the engagement-rate fraction; counts pass through.
func displayValue(metric string, v float64) float64 {
	if metric == MetricEngagementRate {
		return round4(v)
	}
	return v
}

// windowLabel humanises the post's age for the "over its first …" heading.
func windowLabel(age time.Duration) string {
	if mins := int(age.Minutes()); mins < 60 {
		if mins < 1 {
			mins = 1
		}
		return "first " + plural(mins, "minute")
	}
	if hours := int(age.Hours()); hours < 48 {
		return "first " + plural(hours, "hour")
	}
	return "first " + plural(int(age.Hours())/24, "day")
}

func hoursPhrase(h int) string { return plural(h, "hour") }

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func round1(f float64) float64 { return math.Round(f*10) / 10 }
func round2(f float64) float64 { return math.Round(f*100) / 100 }
func round4(f float64) float64 { return math.Round(f*10000) / 10000 }
