package pieces

import (
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/analytics/performers"
)

func TestSeenByOf(t *testing.T) {
	m := Metrics{Impressions: 100, Reach: 80, Views: 60}
	for slug, want := range map[string]string{
		"twitter": MetricImpressions, "linkedin": MetricImpressions, "facebook": MetricReach, "instagram": MetricReach,
		"threads": MetricViews, "youtube": MetricViews, "tiktok": MetricViews, "pinterest": MetricImpressions,
		"bluesky": MetricReach,
	} {
		if got := SeenByOf(slug, m); got.Metric != want || got.Value != m.audience(want) {
			t.Errorf("%s: %+v, want %s", slug, got, want)
		}
	}
	// The first metric with a value: Threads without views falls back to
	// impressions; Instagram without reach to views.
	if got := SeenByOf("threads", Metrics{Impressions: 40}); got != (SeenBy{MetricImpressions, 40}) {
		t.Errorf("threads fallback = %+v", got)
	}
	if got := SeenByOf("instagram", Metrics{Views: 30, Impressions: 50}); got != (SeenBy{MetricViews, 30}) {
		t.Errorf("instagram fallback = %+v", got)
	}
	// All zero: the platform's first metric, at 0.
	if got := SeenByOf("facebook", Metrics{}); got != (SeenBy{MetricReach, 0}) {
		t.Errorf("all zero = %+v", got)
	}
}

func member(id, platform string, at int, mult *float64, likes int) Member {
	return Member{
		PostID: id, PlatformID: platform, PlatformSlug: "linkedin",
		PublishedAt:    time.Date(2026, 12, at, 9, 0, 0, 0, time.UTC),
		Metrics:        &Metrics{Reach: 100, Likes: likes, Comments: 1, Shares: 1, Clicks: 3, EngagementRate: 0.05},
		AgainstTypical: mult,
	}
}

func TestRowAndState(t *testing.T) {
	ready := member("a", "li", 1, nil, 10)
	ready.Baseline = "insufficient_history"
	r := Row(ready)
	if r.MetricsState != StateReady || *r.Reactions != 10 || *r.LinkClicks != 3 || *r.Engagements != 12 || *r.Interactions != 15 ||
		r.EngagementRate == nil || r.AgainstTypical != nil || r.Direction != nil || *r.Baseline != "insufficient_history" {
		t.Errorf("ready row = %+v", r)
	}
	ready.AgainstTypical, ready.Baseline = new(1.2), ""
	if r := Row(ready); *r.Direction != "above" || r.Baseline != nil {
		t.Errorf("scored row = %+v", r)
	}
	// The row shows the multiple rounded but judges it unrounded: 1.196 is
	// 1.2 on screen and still typical, as the board by post has it.
	ready.AgainstTypical = new(1.196)
	if r := Row(ready); *r.AgainstTypical != 1.2 || *r.Direction != "typical" {
		t.Errorf("unrounded 1.196 = %v, %s", *r.AgainstTypical, *r.Direction)
	}
	dark := member("b", "li", 1, nil, 0)
	dark.Metrics.Reach, dark.Baseline = 0, "no_reach"
	if r := Row(dark); r.EngagementRate != nil || *r.Baseline != "no_reach" {
		t.Errorf("no reach: rate %v, baseline %v", r.EngagementRate, r.Baseline)
	}
	awaiting := Member{PostID: "c", Tracked: true}
	untracked := Member{PostID: "d"}
	for m, want := range map[*Member]string{&awaiting: StateAwaiting, &untracked: StateNotTracked} {
		if r := Row(*m); r.MetricsState != want || r.Reactions != nil || r.Interactions != nil || r.SeenBy != nil || r.Baseline != nil {
			t.Errorf("%s row = %+v", m.PostID, r)
		}
	}
}

func TestSumAndBest(t *testing.T) {
	members := []Member{
		member("low", "li", 1, new(0.5), 100),
		member("high", "th", 2, new(1.5), 1),
		member("none", "x", 3, nil, 500),
		{PostID: "awaiting", Tracked: true},
	}
	if got := Sum(members); got != (Totals{Reactions: 601, Comments: 3, Shares: 3, LinkClicks: 9, Engagements: 607, Interactions: 616}) {
		t.Errorf("totals = %+v", got)
	}
	if b := Best(members); b == nil || b.PostID != "high" {
		t.Errorf("best = %v, want the highest multiple", b)
	}
	// Multiples that round alike are still told apart.
	near := []Member{member("lower", "li", 1, new(1.196), 50), member("higher", "th", 2, new(1.204), 1)}
	if b := Best(near); b.PostID != "higher" {
		t.Errorf("best of 1.196 and 1.204 = %s, want higher", b.PostID)
	}
	// Without multiples: the most interactions, then the earliest.
	noBase := []Member{member("a", "li", 2, nil, 5), member("b", "th", 1, nil, 9), member("c", "x", 3, nil, 9)}
	if b := Best(noBase); b.PostID != "b" {
		t.Errorf("best without baselines = %s, want b", b.PostID)
	}
	// Link clicks count: fewer likes but more clicks does better.
	clicked := member("clicked", "x", 3, nil, 7)
	clicked.Metrics.Clicks = 10
	if b := Best(append(noBase, clicked)); b.PostID != "clicked" {
		t.Errorf("best with clicks = %s, want clicked", b.PostID)
	}
	if b := Best([]Member{{PostID: "x", Tracked: true}}); b != nil {
		t.Errorf("best with no figures = %v", b)
	}
}

// TestInteractionsMockup is the approved mockup's message: its rows' interactions add up
// to the tile's 1,833, and engagements stay likes + comments + shares.
func TestInteractionsMockup(t *testing.T) {
	counts := map[string][4]int{ // reactions, comments, shares, link clicks
		"li": {640, 44, 36, 100}, "fb": {300, 20, 50, 90}, "th": {150, 12, 25, 40}, "x": {120, 10, 20, 52}, "ig": {74, 10, 10, 30},
	}
	var members []Member
	rows := 0
	for platform, c := range counts {
		m := Member{PostID: "p_" + platform, PlatformID: platform,
			Metrics: &Metrics{Reach: 1000, Likes: c[0], Comments: c[1], Shares: c[2], Clicks: c[3]}}
		members = append(members, m)
		rows += *Row(m).Interactions
	}
	if r := Row(members[slices.IndexFunc(members, func(m Member) bool { return m.PlatformID == "li" })]); *r.Interactions != 820 || *r.Engagements != 720 {
		t.Errorf("li row = %d interactions, %d engagements; want 820, 720", *r.Interactions, *r.Engagements)
	}
	want := Totals{Reactions: 1284, Comments: 96, Shares: 141, LinkClicks: 312, Engagements: 1521, Interactions: 1833}
	if got := Sum(members); got != want || rows != want.Interactions {
		t.Errorf("totals = %+v, rows add up to %d; want %+v", got, rows, want)
	}
	msg := Message{PieceID: "s", PostID: "p_li", Members: members}
	if row := BuildMessages([]Message{msg}, 5).Best[0]; row.Interactions != 1833 || row.Engagements != 1521 {
		t.Errorf("message row = %d interactions, %d engagements", row.Interactions, row.Engagements)
	}
}

// TestBuildMessagesRanksOnInteractions: link clicks can lift a message over
// one with more likes.
func TestBuildMessagesRanksOnInteractions(t *testing.T) {
	liked := member("liked", "li", 1, nil, 50) // 52 engagements, 55 interactions
	clicked := member("clicked", "li", 1, nil, 40)
	clicked.Metrics.Clicks = 20 // 42 engagements, 62 interactions
	res := BuildMessages([]Message{
		{PostID: "liked", Date: liked.PublishedAt, Members: []Member{liked}},
		{PostID: "clicked", Date: clicked.PublishedAt, Members: []Member{clicked}},
	}, 1)
	if top := res.Best[0]; top.PostID != "clicked" || top.Interactions != 62 || top.Engagements != 42 {
		t.Errorf("top = %+v, want clicked on 62 interactions", top)
	}
}

func TestBuildMessages(t *testing.T) {
	msgs := []Message{
		{PieceID: "s1", PostID: "o1", CampaignID: "c1", Title: "Launch", Date: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			Members: []Member{member("o1", "li", 1, new(1.3), 10), member("a1", "th", 5, new(0.7), 20)}},
		{PostID: "solo", CampaignID: "c1", Title: "Solo", Date: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
			Members: []Member{member("solo", "x", 3, nil, 40)}},
		{PostID: "tie", CampaignID: "c2", Title: "Tie", Date: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC),
			Members: []Member{member("tie", "x", 4, nil, 40)}},
	}
	res := BuildMessages(msgs, 2)
	if res.TotalMessages != 3 || res.TotalPosts != 4 {
		t.Fatalf("totals = %d messages, %d posts", res.TotalMessages, res.TotalPosts)
	}
	ids := func(rows []MessageRow) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			out[i] = r.PostID
		}
		return out
	}
	// 42 each for tie and solo: the later message first.
	if got := ids(res.Best); !slices.Equal(got, []string{"tie", "solo"}) {
		t.Errorf("best = %v", got)
	}
	if got := ids(res.Worst); !slices.Equal(got, []string{"o1"}) {
		t.Errorf("worst = %v", got)
	}
	set := res.Worst[0]
	if set.PieceID == nil || *set.PieceID != "s1" || set.Engagements != 34 || set.Interactions != 40 || !slices.Equal(set.Platforms, []string{"li", "th"}) ||
		*set.BestPlatformID != "li" || set.CampaignID != "c1" {
		t.Errorf("set row = %+v", set)
	}
	if solo := res.Best[1]; solo.PieceID != nil || solo.BestPlatformID == nil {
		t.Errorf("one-post message = %+v", solo)
	}
	// A message of one post carries its account and reach; one of more
	// doesn't.
	if solo := res.Best[1]; solo.Account == nil || solo.Reach == nil || *solo.Reach != 100 || solo.ReachStillAccruing == nil {
		t.Errorf("one-post message account and reach = %+v", solo)
	}
	if set.Account != nil || set.Reach != nil || set.ReachStillAccruing != nil {
		t.Errorf("set row carries account or reach: %+v", set)
	}
	// Keeping only some members sums only those, and a set narrowed to one
	// carries that member's account and reach.
	msgs[0].Members[1].Account = performers.Account{ID: "acc-th", Username: "th"}
	msgs[0].Members[1].Metrics.Reach, msgs[0].Members[1].ReachStillAccruing = 70, true
	kept, ok := KeepMembers(msgs[0], func(m Member) bool { return m.PlatformID == "th" })
	if !ok {
		t.Fatal("no member kept")
	}
	if row := BuildMessages([]Message{kept}, 5).Best[0]; row.Engagements != 22 || row.Account == nil || row.Account.ID != "acc-th" ||
		*row.Reach != 70 || !*row.ReachStillAccruing {
		t.Errorf("platform filter = %+v", row)
	}
	if _, ok := KeepMembers(msgs[0], func(Member) bool { return false }); ok {
		t.Error("a message with no member left was kept")
	}
	// The limit is clamped to 20.
	if res := BuildMessages(make([]Message, 30), 50); len(res.Best) != 20 || len(res.Worst) != 10 {
		t.Errorf("clamped = %d best, %d worst", len(res.Best), len(res.Worst))
	}
}

func TestBuildGrid(t *testing.T) {
	two := member("li2", "li", 2, new(1.8), 5)
	two.SocialAccountID = "acc-2"
	awaiting := Member{PostID: "th1", PlatformID: "th", Tracked: true}
	msgs := []Message{
		{PieceID: "s1", PostID: "o1", Title: "Older", Date: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			Members: []Member{member("o1", "li", 1, new(0.9), 10), two, awaiting}},
		{PostID: "solo", Title: "Newer", Date: time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
			Members: []Member{member("solo", "x", 5, nil, 1)}},
	}
	g := BuildGrid(msgs, []string{"x", "th", "li", "fb"})
	if !slices.Equal(g.Platforms, []string{"x", "th", "li"}) {
		t.Fatalf("platforms = %v", g.Platforms)
	}
	if len(g.Rows) != 2 || g.Rows[0].PostID != "solo" {
		t.Fatalf("rows = %+v", g.Rows)
	}
	for _, row := range g.Rows {
		if len(row.Cells) != 3 {
			t.Errorf("row %s has %d cells, want every platform", row.PostID, len(row.Cells))
		}
	}
	if c := g.Rows[0].Cells["li"]; c != nil {
		t.Errorf("solo on LinkedIn = %+v, want a dash", c)
	}
	set := g.Rows[1]
	if c := set.Cells["li"]; c == nil || c.PostID != "li2" || *c.Direction != "above" {
		t.Errorf("two LinkedIn accounts = %+v, want the better one", c)
	}
	if c := set.Cells["th"]; c == nil || c.MetricsState != StateAwaiting || c.AgainstTypical != nil {
		t.Errorf("awaiting cell = %+v", c)
	}
	if c := g.Rows[0].Cells["x"]; c == nil || c.Baseline != nil || c.AgainstTypical != nil {
		t.Errorf("unscored ready cell = %+v", c)
	}
}
