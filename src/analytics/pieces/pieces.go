// Package pieces measures a message across platforms: an original and its
// adaptations (a set), or a post in no set, which is a message of one post.
// It is pure: the reads hand it the published members, their analytics rows
// and their scores, and it assembles the set's side-by-side rows and totals,
// the performers board by message, and the campaign's message × platform
// grid.
//
// Counts (reactions, comments, shares, link clicks, interactions) are summed
// across a message. A platform's audience figure ("seen by") is its own
// metric and is never summed, nor are reach, impressions, views or followers.
package pieces

import (
	"cmp"
	"math"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/analytics/performers"
)

// Metrics states of a published member.
const (
	// StateReady: the post has figures.
	StateReady = "ready"
	// StateAwaiting: it went out through a publisher, and the refresh hasn't
	// covered it yet.
	StateAwaiting = "awaiting_platform"
	// StateNotTracked: its platform shares no stats, or it was published by
	// hand.
	StateNotTracked = "not_tracked"
)

// Audience metrics a platform reports.
const (
	MetricImpressions = "impressions"
	MetricReach       = "reach"
	MetricViews       = "views"
)

// seenByOrder is each platform's audience figure: the first metric with a
// non-zero value, by Zernio slug.
var seenByOrder = map[string][]string{
	"twitter":   {MetricImpressions, MetricViews},
	"linkedin":  {MetricImpressions, MetricReach},
	"facebook":  {MetricReach, MetricImpressions, MetricViews},
	"instagram": {MetricReach, MetricViews, MetricImpressions},
	"threads":   {MetricViews, MetricImpressions},
	"youtube":   {MetricViews, MetricImpressions},
	"tiktok":    {MetricViews, MetricImpressions},
	"pinterest": {MetricImpressions, MetricReach},
}

// defaultSeenByOrder is any other platform's.
var defaultSeenByOrder = []string{MetricReach, MetricImpressions, MetricViews}

// Metrics are a post's figures.
type Metrics struct {
	Impressions    int
	Reach          int
	Views          int
	Likes          int
	Comments       int
	Shares         int
	Clicks         int
	EngagementRate float64
	LastCheckedAt  time.Time
}

// Engagements are likes + comments + shares, the board by post's measure.
func (m Metrics) Engagements() int { return m.Likes + m.Comments + m.Shares }

// Interactions are a message's measure: engagements plus link clicks.
func (m Metrics) Interactions() int { return m.Engagements() + m.Clicks }

func (m Metrics) audience(metric string) int {
	switch metric {
	case MetricImpressions:
		return m.Impressions
	case MetricViews:
		return m.Views
	}
	return m.Reach
}

// SeenBy is a platform's own audience figure.
type SeenBy struct {
	Metric string `json:"metric" enums:"impressions,reach,views"`
	Value  int    `json:"value"`
}

// SeenByOf is the audience figure of a post on the platform with slug: its
// first metric with a value, or its first metric when all are zero.
func SeenByOf(slug string, m Metrics) SeenBy {
	order, ok := seenByOrder[slug]
	if !ok {
		order = defaultSeenByOrder
	}
	for _, metric := range order {
		if v := m.audience(metric); v > 0 {
			return SeenBy{Metric: metric, Value: v}
		}
	}
	return SeenBy{Metric: order[0], Value: 0}
}

// Member is a published post of a message.
type Member struct {
	PostID          string
	PieceID         string
	CampaignID      string
	PlatformID      string
	PlatformSlug    string
	SocialAccountID string
	Title           string
	PublishedAt     time.Time
	IsOriginal      bool
	// Tracked reports that figures are expected: its platform shares stats
	// and it went out through a publisher.
	Tracked bool
	// Metrics are its figures; nil without an analytics row.
	Metrics *Metrics
	// AgainstTypical is its engagement rate against its platform's usual at
	// the same age, unrounded; nil with Baseline saying why. Rows round it.
	AgainstTypical *float64
	Baseline       string
	// ReachStillAccruing reports that it is too young for its reach to have
	// settled, as the board by post says.
	ReachStillAccruing bool
	// Account is its account as the board by post labels it, or its social
	// account when its analytics row names none.
	Account performers.Account
}

// State is the member's metrics state.
func (m Member) State() string {
	switch {
	case m.Metrics != nil:
		return StateReady
	case m.Tracked:
		return StateAwaiting
	}
	return StateNotTracked
}

// DirectionOf is how a multiple compares with the usual; nil with it.
func DirectionOf(mult *float64) *string {
	if mult == nil {
		return nil
	}
	d := performers.Direction(*mult)
	return &d
}

// PostRow is a published member as the set read shows it. Every figure is
// null unless MetricsState is ready.
type PostRow struct {
	PostID          string    `json:"post_id"`
	PlatformID      string    `json:"platform_id"`
	SocialAccountID string    `json:"social_account_id"`
	IsOriginal      bool      `json:"is_original"`
	PublishedAt     time.Time `json:"published_at"`
	SeenBy          *SeenBy   `json:"seen_by"`
	Reactions       *int      `json:"reactions"`
	Comments        *int      `json:"comments"`
	Shares          *int      `json:"shares"`
	LinkClicks      *int      `json:"link_clicks"`
	Engagements     *int      `json:"engagements"`
	// Interactions are reactions + comments + shares + link clicks.
	Interactions *int `json:"interactions"`
	// EngagementRate is engagements ÷ that platform's reach; null when it
	// reached no one.
	EngagementRate *float64 `json:"engagement_rate"`
	AgainstTypical *float64 `json:"against_typical"`
	Direction      *string  `json:"direction" enums:"above,typical,below"`
	// Baseline is why a ready row has no against_typical.
	Baseline     *string `json:"baseline" enums:"insufficient_history,no_reach"`
	MetricsState string  `json:"metrics_state" enums:"ready,awaiting_platform,not_tracked"`
}

// Row is m as the set read shows it.
func Row(m Member) PostRow {
	r := PostRow{PostID: m.PostID, PlatformID: m.PlatformID, SocialAccountID: m.SocialAccountID,
		IsOriginal: m.IsOriginal, PublishedAt: m.PublishedAt, MetricsState: m.State()}
	if m.Metrics == nil {
		return r
	}
	mt := *m.Metrics
	seen := SeenByOf(m.PlatformSlug, mt)
	r.SeenBy = &seen
	r.Reactions, r.Comments, r.Shares = new(mt.Likes), new(mt.Comments), new(mt.Shares)
	r.LinkClicks, r.Engagements, r.Interactions = new(mt.Clicks), new(mt.Engagements()), new(mt.Interactions())
	if mt.Reach > 0 {
		r.EngagementRate = new(mt.EngagementRate)
	}
	r.AgainstTypical, r.Direction = rounded(m.AgainstTypical), DirectionOf(m.AgainstTypical)
	if m.AgainstTypical == nil && m.Baseline != "" {
		r.Baseline = new(m.Baseline)
	}
	return r
}

// rounded is mult to two places; nil with it.
func rounded(mult *float64) *float64 {
	if mult == nil {
		return nil
	}
	return new(math.Round(*mult*100) / 100)
}

// Totals are a message's summed counts. There is no audience total.
type Totals struct {
	Reactions   int `json:"reactions"`
	Comments    int `json:"comments"`
	Shares      int `json:"shares"`
	LinkClicks  int `json:"link_clicks"`
	Engagements int `json:"engagements"`
	// Interactions are reactions + comments + shares + link clicks.
	Interactions int `json:"interactions"`
}

// Sum adds up the counts of members with figures.
func Sum(members []Member) Totals {
	var t Totals
	for _, m := range members {
		if m.Metrics == nil {
			continue
		}
		t.Reactions += m.Metrics.Likes
		t.Comments += m.Metrics.Comments
		t.Shares += m.Metrics.Shares
		t.LinkClicks += m.Metrics.Clicks
		t.Engagements += m.Metrics.Engagements()
		t.Interactions += m.Metrics.Interactions()
	}
	return t
}

// Best is the member that did best against its usual: the highest
// against_typical, those without one after; then the most interactions, then
// the earliest published. Nil when no member has figures.
func Best(members []Member) *Member {
	var best *Member
	for i := range members {
		m := &members[i]
		if m.Metrics != nil && (best == nil || better(m, best)) {
			best = m
		}
	}
	return best
}

func better(a, b *Member) bool {
	switch {
	case a.AgainstTypical != nil && b.AgainstTypical == nil:
		return true
	case a.AgainstTypical == nil && b.AgainstTypical != nil:
		return false
	case a.AgainstTypical != nil && *a.AgainstTypical != *b.AgainstTypical:
		return *a.AgainstTypical > *b.AgainstTypical
	}
	if ia, ib := a.Metrics.Interactions(), b.Metrics.Interactions(); ia != ib {
		return ia > ib
	}
	return a.PublishedAt.Before(b.PublishedAt)
}

// UpdatedAt is when the members' figures were last checked.
func UpdatedAt(members []Member) time.Time {
	var at time.Time
	for _, m := range members {
		if m.Metrics != nil && m.Metrics.LastCheckedAt.After(at) {
			at = m.Metrics.LastCheckedAt
		}
	}
	return at
}

// Message is a set, or a post in no set, with its published members.
type Message struct {
	// PieceID is empty for a post in no set.
	PieceID string
	// PostID is the original's, or the post's.
	PostID     string
	CampaignID string
	Title      string
	// Date is the original's publish time, or the earliest member's when
	// the original isn't published.
	Date    time.Time
	Members []Member
}

// sortMembers orders members by publish time.
func sortMembers(members []Member) {
	slices.SortStableFunc(members, func(a, b Member) int {
		return cmp.Or(a.PublishedAt.Compare(b.PublishedAt), cmp.Compare(a.PostID, b.PostID))
	})
}
