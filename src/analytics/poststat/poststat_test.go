package poststat

import (
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// sample builds one age-day-0 baseline observation for a platform post.
func sample(platform, id string, reach, interactions, impressions, saves, clicks int) AgeSample {
	return AgeSample{
		Platform: platform, PostID: id, AgeDay: 0,
		Reach: reach, Interactions: interactions,
		Impressions: impressions, Saves: saves, Clicks: clicks,
	}
}

func cardByMetric(cards []Card, metric string) (Card, bool) {
	for _, c := range cards {
		if c.Metric == metric {
			return c, true
		}
	}
	return Card{}, false
}

func approx(got, want float64) bool { return math.Abs(got-want) < 1e-9 }

// TestBuild_ScreenshotBands is the core acceptance check: a high multiplier on a
// tight-spread metric (reach 2.8×) reads "above", while a similar-or-larger
// multiplier on a wide-spread metric (saves 1.62×, clicks 1.70×) still reads
// "typical" — because the band is p25/p75-at-age, not a fixed threshold. A single
// fixed cutoff would wrongly flag saves/clicks as "above".
func TestBuild_ScreenshotBands(t *testing.T) {
	const pf = "instagram"
	// Five baseline posts, each with an age-day-0 observation. Reach/impressions/
	// interactions are tightly clustered; saves/clicks are widely dispersed.
	samples := []AgeSample{
		sample(pf, "p1", 600, 28, 850, 3, 5),
		sample(pf, "p2", 630, 31, 900, 8, 12),
		sample(pf, "p3", 657, 33, 932, 13, 20),
		sample(pf, "p4", 680, 35, 980, 25, 40),
		sample(pf, "p5", 700, 38, 1020, 60, 80),
	}

	resp := Build(Inputs{
		Now:       time.Unix(1_700_000_000, 0).UTC(),
		UpdatedAt: time.Unix(1_700_000_000, 0).UTC(),
		Header:    PostHeader{PostID: "target", Title: "Why we photograph every implant"},
		Age:       4 * time.Hour,
		Platform:  pf,
		Samples:   samples,
		Current: &Metrics{
			Reach: 1840, Impressions: 2610, Interactions: 96,
			Saves: 21, Clicks: 34, EngagementRate: 0.052,
		},
		Snapshots: []Snapshot{
			{AgeHours: 1, Metrics: Metrics{Reach: 640, Impressions: 900, Interactions: 30, Saves: 6, Clicks: 10}},
			{AgeHours: 2, Metrics: Metrics{Reach: 1120, Impressions: 1600, Interactions: 55, Saves: 12, Clicks: 20}},
			{AgeHours: 4, Metrics: Metrics{Reach: 1840, Impressions: 2610, Interactions: 96, Saves: 21, Clicks: 34}},
		},
		Lifespan: &Lifespan{T50Hours: 19, T95Hours: 82, SettledPosts: 74},
	})

	if resp.Overview.State != stateReady {
		t.Fatalf("state = %q, want ready", resp.Overview.State)
	}
	if !resp.StillCounting {
		t.Fatalf("still_counting = false, want true (age 4h < t95 82h)")
	}

	cases := []struct {
		metric string
		band   string
		mult   float64
	}{
		{MetricReach, "above", 2.8},
		{MetricImpressions, "above", 2.8},
		{MetricInteractions, "above", 2.91},
		{MetricSaves, "typical", 1.62},
		{MetricClicks, "typical", 1.7},
	}
	for _, tc := range cases {
		card, ok := cardByMetric(resp.Overview.Cards, tc.metric)
		if !ok {
			t.Fatalf("no card for %s", tc.metric)
		}
		if card.Baseline != "" {
			t.Fatalf("%s: baseline = %q, want a computed band", tc.metric, card.Baseline)
		}
		if card.Band != tc.band {
			t.Errorf("%s: band = %q, want %q", tc.metric, card.Band, tc.band)
		}
		if card.AgainstTypical == nil || !approx(*card.AgainstTypical, tc.mult) {
			t.Errorf("%s: against_typical = %v, want %v", tc.metric, card.AgainstTypical, tc.mult)
		}
	}

	// Narrative: pace (reach above + half-life) then the settled-post note.
	if len(resp.Overview.Narrative) != 2 {
		t.Fatalf("narrative = %d insights, want 2: %+v", len(resp.Overview.Narrative), resp.Overview.Narrative)
	}
	pace := resp.Overview.Narrative[0]
	if pace.ID != "pace" || !contains(pace.Text, "Well ahead") || !contains(pace.Text, "19 hours") {
		t.Errorf("pace insight = %+v", pace)
	}
	if half := resp.Overview.Narrative[1]; half.ID != "half_life" || !contains(half.Text, "74 finished posts") {
		t.Errorf("half_life insight = %+v", half)
	}

	// Series: running-total, anchored at publish, ending on the card figure.
	reach := resp.Series[MetricReach]
	if len(reach) == 0 {
		t.Fatalf("empty reach series")
	}
	if reach[0].AgeHours != 0 || reach[0].Value != 0 {
		t.Errorf("reach series should anchor at (0,0), got %+v", reach[0])
	}
	if last := reach[len(reach)-1]; last.Value != 1840 {
		t.Errorf("reach series should end on 1840, got %v", last.Value)
	}
}

// TestBuild_AwaitingPlatform: a post with no reported metrics yet returns the
// header + awaiting_platform overview (no cards/series), never zeros.
func TestBuild_AwaitingPlatform(t *testing.T) {
	resp := Build(Inputs{
		Now:      time.Unix(1_700_000_000, 0).UTC(),
		Header:   PostHeader{PostID: "fresh", Title: "Just out"},
		Age:      40 * time.Minute,
		Platform: "instagram",
		Current:  nil,
	})
	if resp.Overview.State != stateAwaitingPlatform {
		t.Fatalf("state = %q, want awaiting_platform", resp.Overview.State)
	}
	if len(resp.Overview.Cards) != 0 || len(resp.Series) != 0 {
		t.Fatalf("awaiting should have no cards/series, got %d cards / %d series", len(resp.Overview.Cards), len(resp.Series))
	}
	if resp.Overview.WindowLabel != "first 40 minutes" {
		t.Errorf("window_label = %q, want %q", resp.Overview.WindowLabel, "first 40 minutes")
	}
	if !resp.StillCounting {
		t.Errorf("awaiting post should be still_counting")
	}
}

// TestBuild_ThinBaseline: below the per-platform post floor, cards degrade to
// insufficient_history (value shown, no multiplier/band), not a 500 or omission.
func TestBuild_ThinBaseline(t *testing.T) {
	resp := Build(Inputs{
		Now:      time.Unix(1_700_000_000, 0).UTC(),
		Header:   PostHeader{PostID: "target"},
		Age:      4 * time.Hour,
		Platform: "instagram",
		Current:  &Metrics{Reach: 1840, Impressions: 2610, Interactions: 96, Saves: 21, Clicks: 34, EngagementRate: 0.052},
		Samples:  []AgeSample{sample("instagram", "p1", 600, 28, 850, 3, 5)}, // 1 post < baselineMinPosts
	})
	if len(resp.Overview.Cards) != len(metricOrder) {
		t.Fatalf("want %d cards, got %d", len(metricOrder), len(resp.Overview.Cards))
	}
	reach, _ := cardByMetric(resp.Overview.Cards, MetricReach)
	if reach.Baseline != baselineInsufficient {
		t.Errorf("reach baseline = %q, want insufficient_history", reach.Baseline)
	}
	if reach.AgainstTypical != nil || reach.Band != "" {
		t.Errorf("thin-baseline card should carry no multiplier/band, got %+v", reach)
	}
	if reach.Value != 1840 {
		t.Errorf("value should still be shown, got %v", reach.Value)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// daySamples builds one platform post's per-age-day observations from its reach
// by day (day i = reach[i]); the other counts scale off reach so every metric has
// a usual range.
func daySamples(platform, id string, reach ...int) []AgeSample {
	out := make([]AgeSample, 0, len(reach))
	for d, r := range reach {
		out = append(out, AgeSample{
			Platform: platform, PostID: id, AgeDay: d,
			Reach: r, Interactions: r / 20, Impressions: r * 3 / 2, Saves: r / 100, Clicks: r / 50,
		})
	}
	return out
}

// multiDaySamples is four LinkedIn posts observed on age-days 0..3.
func multiDaySamples() []AgeSample {
	var s []AgeSample
	s = append(s, daySamples("linkedin", "a", 400, 600, 700, 720)...)
	s = append(s, daySamples("linkedin", "b", 500, 800, 900, 950)...)
	s = append(s, daySamples("linkedin", "c", 600, 900, 1000, 1100)...)
	s = append(s, daySamples("linkedin", "d", 800, 1200, 1400, 1500)...)
	return s
}

func buildAt(age time.Duration, samples []AgeSample, snaps []Snapshot, life *Lifespan) Response {
	return Build(Inputs{
		Now:       time.Unix(1_700_000_000, 0).UTC(),
		Header:    PostHeader{PostID: "target"},
		Age:       age,
		Platform:  "linkedin",
		Current:   &Metrics{Reach: 1369, Impressions: 2000, Interactions: 28, Saves: 9, Clicks: 20, EngagementRate: 0.0205},
		Samples:   samples,
		Snapshots: snaps,
		Lifespan:  life,
	})
}

func ages(pts []TypicalPoint) []int {
	if len(pts) == 0 {
		return nil
	}
	out := make([]int, 0, len(pts))
	for _, p := range pts {
		out = append(out, p.AgeHours)
	}
	return out
}

// TestBuild_CardTypical: the usual range rides on exactly the cards that carry a
// multiplier, and value ÷ typical.p50 is that multiplier.
func TestBuild_CardTypical(t *testing.T) {
	resp := buildAt(50*time.Hour, multiDaySamples(), nil, nil)
	for _, c := range resp.Overview.Cards {
		if (c.Typical == nil) != (c.AgainstTypical == nil) {
			t.Fatalf("%s: typical %v but against_typical %v", c.Metric, c.Typical, c.AgainstTypical)
		}
		if c.Typical == nil {
			t.Fatalf("%s: want a usual range on a four-post baseline", c.Metric)
		}
		if c.Typical.P25 > c.Typical.P50 || c.Typical.P50 > c.Typical.P75 {
			t.Errorf("%s: quartiles out of order: %+v", c.Metric, *c.Typical)
		}
		if got := c.Value / c.Typical.P50; math.Abs(got-*c.AgainstTypical) > 0.011 {
			t.Errorf("%s: value/p50 = %v, against_typical = %v", c.Metric, got, *c.AgainstTypical)
		}
	}
	// Day 2 reach values 700/900/1000/1400 → p25 850, p50 950, p75 1100.
	reach, _ := cardByMetric(resp.Overview.Cards, MetricReach)
	if want := (Quartiles{P25: 850, P50: 950, P75: 1100}); *reach.Typical != want {
		t.Errorf("reach typical = %+v, want %+v", *reach.Typical, want)
	}
	er, _ := cardByMetric(resp.Overview.Cards, MetricEngagementRate)
	if er.Typical.P50 >= 1 || er.Typical.P50 != round4(er.Typical.P50) {
		t.Errorf("engagement rate typical should be a fraction rounded to 4 places, got %+v", *er.Typical)
	}

	thin := buildAt(50*time.Hour, multiDaySamples()[:4], nil, nil) // one post
	for _, c := range thin.Overview.Cards {
		if c.Typical != nil {
			t.Errorf("%s: thin baseline should carry no typical, got %+v", c.Metric, *c.Typical)
		}
	}
	if len(thin.TypicalSeries) != 0 {
		t.Errorf("thin baseline should have an empty typical_series, got %v", thin.TypicalSeries)
	}
}

// TestBuild_EngagementRateMatchesItsUsualRange: a normal post's stored rate is
// interactions ÷ reach, the unit its usual range is built in, so the card's
// value sits in the same order of magnitude as typical.p50 and its multiplier
// reads like the other measures'.
func TestBuild_EngagementRateMatchesItsUsualRange(t *testing.T) {
	cur := Metrics{Reach: 950, Impressions: 1425, Interactions: 46, Saves: 9, Clicks: 19}
	cur.EngagementRate = float64(cur.Interactions) / float64(cur.Reach)
	resp := Build(Inputs{
		Now:      time.Unix(1_700_000_000, 0).UTC(),
		Header:   PostHeader{PostID: "target"},
		Age:      50 * time.Hour,
		Platform: "linkedin",
		Current:  &cur,
		Samples:  multiDaySamples(),
		Snapshots: []Snapshot{
			{AgeHours: 24, Metrics: Metrics{Reach: 600, Interactions: 30, EngagementRate: 0.05}},
			{AgeHours: 50, Metrics: cur},
		},
	})
	er, ok := cardByMetric(resp.Overview.Cards, MetricEngagementRate)
	if !ok || er.Typical == nil || er.AgainstTypical == nil {
		t.Fatalf("want an engagement-rate card with a usual range, got %+v", er)
	}
	if ratio := er.Value / er.Typical.P50; ratio < 0.1 || ratio > 10 {
		t.Errorf("value %v and typical.p50 %v are not the same order of magnitude", er.Value, er.Typical.P50)
	}
	reach, _ := cardByMetric(resp.Overview.Cards, MetricReach)
	if math.Abs(*er.AgainstTypical-*reach.AgainstTypical) > 0.5 {
		t.Errorf("against_typical: engagement rate %v, reach %v; want the same range for a typical post", *er.AgainstTypical, *reach.AgainstTypical)
	}
	pts := resp.Series[MetricEngagementRate]
	if len(pts) == 0 || pts[len(pts)-1].Value != er.Value {
		t.Errorf("series.engagement_rate's last point should be the card value %v, got %+v", er.Value, pts)
	}
}

// TestBuild_TypicalSeries covers the series shape: end-of-day points, the last
// point at the post's age equal to the card, no duplicate ages, the flat tail
// past the baseline, skipped thin days, and the flow-only anchor.
func TestBuild_TypicalSeries(t *testing.T) {
	thinFirstDay := func() []AgeSample {
		var s []AgeSample
		for _, x := range multiDaySamples() {
			if x.AgeDay > 0 || x.PostID == "a" { // only one post observed on day 0
				s = append(s, x)
			}
		}
		return s
	}
	cases := []struct {
		name     string
		age      time.Duration
		samples  []AgeSample
		wantAges []int
	}{
		{"mid-day", 50 * time.Hour, multiDaySamples(), []int{0, 24, 48, 50}},
		{"exactly two days", 48 * time.Hour, multiDaySamples(), []int{0, 24, 48}},
		{"under a day", 5 * time.Hour, multiDaySamples(), []int{0, 5}},
		{"under an hour", 30 * time.Minute, multiDaySamples(), nil},
		{"past the baseline", 6*24*time.Hour + 2*time.Hour, multiDaySamples(), []int{0, 24, 48, 72, 96, 120, 144, 146}},
		{"thin first day", 50 * time.Hour, thinFirstDay(), []int{0, 48, 50}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := buildAt(tc.age, tc.samples, nil, nil)
			reach, ok := resp.TypicalSeries[MetricReach]
			if !slices.Equal(ages(reach), tc.wantAges) {
				t.Fatalf("reach ages = %v, want %v", ages(reach), tc.wantAges)
			}
			if tc.wantAges == nil {
				if ok {
					t.Errorf("a metric with no usual range should be omitted")
				}
				return
			}
			if reach[0] != (TypicalPoint{}) {
				t.Errorf("reach should anchor at zero, got %+v", reach[0])
			}
			for _, m := range metricOrder {
				pts := resp.TypicalSeries[m]
				if len(pts) == 0 {
					t.Fatalf("%s: empty typical series", m)
				}
				last := pts[len(pts)-1]
				card, _ := cardByMetric(resp.Overview.Cards, m)
				if last.AgeHours != resp.Post.AgeHours {
					t.Errorf("%s: last age = %d, want %d", m, last.AgeHours, resp.Post.AgeHours)
				}
				if card.Typical == nil || (Quartiles{P25: last.P25, P50: last.P50, P75: last.P75}) != *card.Typical {
					t.Errorf("%s: last point %+v != card typical %v", m, last, card.Typical)
				}
			}
			if er := resp.TypicalSeries[MetricEngagementRate]; er[0].AgeHours == 0 {
				t.Errorf("engagement rate should not be anchored at zero, got %+v", er[0])
			}
		})
	}

	// Past the baseline, every day after the last observed one repeats it.
	resp := buildAt(6*24*time.Hour+2*time.Hour, multiDaySamples(), nil, nil)
	reach := resp.TypicalSeries[MetricReach]
	for _, p := range reach[4:] { // ages 96.. read day 3, the plateau
		if p.P25 != reach[4].P25 || p.P50 != reach[4].P50 || p.P75 != reach[4].P75 {
			t.Errorf("tail should be flat at the plateau, got %+v vs %+v", p, reach[4])
		}
	}
}

// TestBuild_TypicalSeriesThinAtAge: when too few baseline posts reach the post's
// age the card has no usual range, so the series doesn't show one either, even
// though earlier days had enough posts.
func TestBuild_TypicalSeriesThinAtAge(t *testing.T) {
	var s []AgeSample
	s = append(s, daySamples("linkedin", "a", 400, 600)...)
	s = append(s, daySamples("linkedin", "b", 500, 800)...)
	s = append(s, daySamples("linkedin", "c", 600)...) // only two posts reach day 1
	resp := buildAt(30*time.Hour, s, nil, nil)
	reach, _ := cardByMetric(resp.Overview.Cards, MetricReach)
	if reach.Typical != nil {
		t.Fatalf("reach card should have no usual range at day 1, got %+v", *reach.Typical)
	}
	if pts, ok := resp.TypicalSeries[MetricReach]; ok {
		t.Errorf("reach series should be omitted when the card has no usual range, got %+v", pts)
	}
}

// TestBuild_TypicalSeriesZeroMedianDays:a day whose median is zero has no usual
// range on the card, so the series skips it too.
func TestBuild_TypicalSeriesZeroMedianDays(t *testing.T) {
	var s []AgeSample
	for i, id := range []string{"a", "b", "c"} {
		s = append(s,
			AgeSample{Platform: "linkedin", PostID: id, AgeDay: 0, Reach: 100 + i, Saves: 0},
			AgeSample{Platform: "linkedin", PostID: id, AgeDay: 1, Reach: 200 + i, Saves: 2 + i},
			AgeSample{Platform: "linkedin", PostID: id, AgeDay: 2, Reach: 300 + i, Saves: 4 + i},
		)
	}
	resp := buildAt(50*time.Hour, s, nil, nil)
	if got := ages(resp.TypicalSeries[MetricSaves]); !slices.Equal(got, []int{0, 48, 50}) {
		t.Errorf("saves ages = %v, want [0 48 50] (day 0 median is zero)", got)
	}
}

func TestPostHalfLife(t *testing.T) {
	snap := func(age, reach int) Snapshot { return Snapshot{AgeHours: age, Metrics: Metrics{Reach: reach}} }
	cases := []struct {
		name    string
		snaps   []Snapshot
		current int
		want    *int
	}{
		{"first crossing", []Snapshot{snap(1, 200), snap(9, 690), snap(30, 1369)}, 1369, new(9)},
		{"exactly half", []Snapshot{snap(2, 100), snap(5, 500)}, 1000, new(5)},
		{"dip after crossing", []Snapshot{snap(3, 100), snap(9, 800), snap(12, 400), snap(40, 1000)}, 1000, new(9)},
		{"negative age clamps", []Snapshot{snap(-1, 600), snap(4, 1000)}, 1000, new(0)},
		{"one snapshot", []Snapshot{snap(4, 1000)}, 1000, nil},
		{"zero reach", []Snapshot{snap(1, 0), snap(4, 0)}, 0, nil},
		{"never reaches half", []Snapshot{snap(1, 10), snap(4, 20)}, 1000, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := postHalfLife(tc.snaps, Metrics{Reach: tc.current})
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("half life = %v, want %v", deref(got), deref(tc.want))
			}
		})
	}
}

func TestBuild_Lifespan(t *testing.T) {
	snaps := []Snapshot{
		{AgeHours: 2, Metrics: Metrics{Reach: 300}},
		{AgeHours: 9, Metrics: Metrics{Reach: 700}},
		{AgeHours: 50, Metrics: Metrics{Reach: 1369}},
	}
	resp := buildAt(50*time.Hour, multiDaySamples(), snaps, &Lifespan{T50Hours: 18, T95Hours: 96, SettledPosts: 42})
	want := LifespanOut{HalfLifeHours: new(9), TypicalHalfLifeHours: new(18), TypicalSettledHours: new(96), SettledPosts: new(42)}
	if !reflect.DeepEqual(resp.Lifespan, want) {
		t.Errorf("lifespan = %s, want %s", mustJSON(t, resp.Lifespan), mustJSON(t, want))
	}

	thin := buildAt(50*time.Hour, multiDaySamples(), snaps, nil)
	if want := (LifespanOut{HalfLifeHours: new(9)}); !reflect.DeepEqual(thin.Lifespan, want) {
		t.Errorf("thin-workspace lifespan = %s, want %s", mustJSON(t, thin.Lifespan), mustJSON(t, want))
	}
}

// TestBuild_AwaitingPlatformNewFields: before the platform reports, the usual
// range series is an empty object and only the workspace's lifespan is known.
func TestBuild_AwaitingPlatformNewFields(t *testing.T) {
	resp := Build(Inputs{
		Now:      time.Unix(1_700_000_000, 0).UTC(),
		Header:   PostHeader{PostID: "fresh"},
		Age:      40 * time.Minute,
		Platform: "linkedin",
		Samples:  multiDaySamples(),
		Lifespan: &Lifespan{T50Hours: 18, T95Hours: 96, SettledPosts: 42},
	})
	body := mustJSON(t, resp)
	for _, want := range []string{
		`"typical_series":{}`,
		`"lifespan":{"half_life_hours":null,"typical_half_life_hours":18,"typical_settled_hours":96,"settled_posts":42}`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response missing %s: %s", want, body)
		}
	}

	// Past the workspace's settling time, a post with no figure yet still counts.
	old := Build(Inputs{Age: 200 * time.Hour, Platform: "linkedin", Lifespan: &Lifespan{T50Hours: 18, T95Hours: 96, SettledPosts: 42}})
	if !old.StillCounting {
		t.Errorf("an awaiting post should be still counting whatever its age")
	}

	none := Build(Inputs{Header: PostHeader{PostID: "fresh"}, Age: time.Hour, Platform: "linkedin"})
	if body := mustJSON(t, none); !strings.Contains(body, `"lifespan":{"half_life_hours":null,"typical_half_life_hours":null,"typical_settled_hours":null,"settled_posts":null}`) {
		t.Errorf("lifespan should be present with null fields: %s", body)
	}
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
