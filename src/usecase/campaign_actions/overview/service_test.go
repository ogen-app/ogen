package overview

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

//go:fix inline

//go:fix inline

func dateUTC(y int, m time.Month, day int) time.Time {
	return time.Date(y, m, day, 9, 0, 0, 0, time.UTC)
}

// testNow is the overview's clock: in week 2 of the goal tests' campaign.
var testNow = dateUTC(2026, 6, 10)

func sampleCampaign() *models.Campaign {
	return &models.Campaign{
		ID:             "camp-1",
		Name:           "Go for AI",
		Status:         models.StatusActive,
		Language:       "en",
		Description:    "d",
		TargetPersona:  "p",
		KeyMessages:    "k",
		ToneGuidelines: "t",
		CampaignTypeID: "type-1",
		CampaignType: &models.CampaignType{
			ID:   "type-1",
			Name: "Awareness",
			Phases: []models.CampaignTypePhase{
				{ID: "p1", Name: "Hook", Purpose: "grab attention", Sequence: 1},
				{ID: "p2", Name: "Nurture", Purpose: "build trust", Sequence: 2},
			},
		},
	}
}

// bucketMap flattens buckets to key→count for order-independent assertions.
func bucketMap(bs []Bucket) map[string]int {
	m := make(map[string]int, len(bs))
	for _, b := range bs {
		m[b.Key] = b.Count
	}
	return m
}

func TestBuildOverview_DistributionAndReconciliation(t *testing.T) {
	posts := []models.Post{
		{ID: "a", CampaignTypePhaseID: new("p1"), PlatformID: "pl1", PlatformPostType: "text-post", Status: models.PostStatusDraft},
		{ID: "b", CampaignTypePhaseID: new("p1"), PlatformID: "pl2", PlatformPostType: "article", Status: models.PostStatusPublished},
		{ID: "c", CampaignTypePhaseID: new("p2"), PlatformID: "pl1", PlatformPostType: "text-post", Status: models.PostStatusPlanned},
		{ID: "d", CampaignTypePhaseID: nil, PlatformID: "", PlatformPostType: "", Status: models.PostStatusScheduled},
	}
	names := map[string]string{"pl1": "LinkedIn", "pl2": "X"}

	ov := buildOverview(sampleCampaign(), posts, names, testNow)

	if ov.Type != "Awareness" {
		t.Fatalf("Type = %q, want Awareness", ov.Type)
	}
	if ov.Brief.Description != "d" || ov.Brief.ToneGuidelines != "t" {
		t.Fatalf("brief not carried through: %+v", ov.Brief)
	}
	if ov.TotalPosts != 4 {
		t.Fatalf("TotalPosts = %d, want 4", ov.TotalPosts)
	}

	// Phases ordered by sequence, with per-phase counts.
	if len(ov.Phases) != 2 || ov.Phases[0].ID != "p1" || ov.Phases[1].ID != "p2" {
		t.Fatalf("phases not in sequence order: %+v", ov.Phases)
	}
	if ov.Phases[0].PostCount != 2 || ov.Phases[1].PostCount != 1 {
		t.Fatalf("phase counts = %d,%d want 2,1", ov.Phases[0].PostCount, ov.Phases[1].PostCount)
	}
	if ov.Distribution.UnassignedPhasePostCount != 1 {
		t.Fatalf("unassigned = %d, want 1", ov.Distribution.UnassignedPhasePostCount)
	}

	// byStatus emits in the fixed lifecycle order: planned, draft, scheduled, published.
	gotStatusOrder := []string{}
	for _, b := range ov.Distribution.ByStatus {
		gotStatusOrder = append(gotStatusOrder, b.Key)
	}
	wantStatusOrder := []string{"planned", "draft", "scheduled", "published"}
	if len(gotStatusOrder) != 4 {
		t.Fatalf("byStatus = %+v", ov.Distribution.ByStatus)
	}
	for i := range wantStatusOrder {
		if gotStatusOrder[i] != wantStatusOrder[i] {
			t.Fatalf("byStatus order = %v, want %v", gotStatusOrder, wantStatusOrder)
		}
	}
	if m := bucketMap(ov.Distribution.ByStatus); m["planned"] != 1 || m["draft"] != 1 || m["scheduled"] != 1 || m["published"] != 1 {
		t.Fatalf("byStatus counts = %+v", m)
	}

	// byPlatform: names resolved; empty platform → "None".
	plat := bucketMap(ov.Distribution.ByPlatform)
	if plat["pl1"] != 2 || plat["pl2"] != 1 || plat[""] != 1 {
		t.Fatalf("byPlatform = %+v", ov.Distribution.ByPlatform)
	}
	if ov.Distribution.ByPlatform[0].Key != "pl1" || ov.Distribution.ByPlatform[0].Label != "LinkedIn" {
		t.Fatalf("byPlatform top = %+v, want pl1/LinkedIn", ov.Distribution.ByPlatform[0])
	}
	for _, b := range ov.Distribution.ByPlatform {
		if b.Key == "" && b.Label != "None" {
			t.Fatalf("empty platform label = %q, want None", b.Label)
		}
	}

	// byContentType: empty slug → "None".
	ct := bucketMap(ov.Distribution.ByContentType)
	if ct["text-post"] != 2 || ct["article"] != 1 || ct[""] != 1 {
		t.Fatalf("byContentType = %+v", ov.Distribution.ByContentType)
	}
	if ov.Distribution.ByContentType[0].Key != "text-post" {
		t.Fatalf("byContentType top = %+v, want text-post", ov.Distribution.ByContentType[0])
	}

	// Totals reconcile across every breakdown.
	assertReconciles(t, ov)

	// buildOverview leaves GeneratedAt zero (the caller stamps it).
	if !ov.GeneratedAt.IsZero() {
		t.Fatalf("GeneratedAt should be stamped by the caller, got %v", ov.GeneratedAt)
	}
}

func TestBuildOverview_StalePhaseCountsAsUnassigned(t *testing.T) {
	posts := []models.Post{
		{ID: "a", CampaignTypePhaseID: new("p1"), PlatformID: "pl1", PlatformPostType: "text-post", Status: models.PostStatusDraft},
		{ID: "b", CampaignTypePhaseID: new("deleted-phase"), PlatformID: "pl1", PlatformPostType: "text-post", Status: models.PostStatusDraft},
	}
	ov := buildOverview(sampleCampaign(), posts, nil, testNow)
	if ov.Phases[0].PostCount != 1 {
		t.Fatalf("p1 count = %d, want 1", ov.Phases[0].PostCount)
	}
	if ov.Distribution.UnassignedPhasePostCount != 1 {
		t.Fatalf("stale phase should count as unassigned, got %d", ov.Distribution.UnassignedPhasePostCount)
	}
	assertReconciles(t, ov)
}

func TestBuildOverview_EmptyCampaign(t *testing.T) {
	ov := buildOverview(sampleCampaign(), nil, nil, testNow)
	if ov.TotalPosts != 0 {
		t.Fatalf("TotalPosts = %d, want 0", ov.TotalPosts)
	}
	if len(ov.Phases) != 2 || ov.Phases[0].PostCount != 0 || ov.Phases[1].PostCount != 0 {
		t.Fatalf("phases should exist with zero counts: %+v", ov.Phases)
	}
	if len(ov.Distribution.ByStatus) != 0 || len(ov.Distribution.ByPlatform) != 0 || len(ov.Distribution.ByContentType) != 0 {
		t.Fatalf("distribution should be empty: %+v", ov.Distribution)
	}
}

func TestBuildOverview_NoCampaignType(t *testing.T) {
	c := sampleCampaign()
	c.CampaignType = nil
	posts := []models.Post{
		{ID: "a", CampaignTypePhaseID: new("p1"), PlatformID: "pl1", PlatformPostType: "text-post", Status: models.PostStatusDraft},
	}
	ov := buildOverview(c, posts, nil, testNow)
	if ov.Type != "type-1" {
		t.Fatalf("Type should fall back to CampaignTypeID, got %q", ov.Type)
	}
	if len(ov.Phases) != 0 {
		t.Fatalf("no type → no phases, got %+v", ov.Phases)
	}
	if ov.Distribution.UnassignedPhasePostCount != 1 {
		t.Fatalf("with no phases every post is unassigned, got %d", ov.Distribution.UnassignedPhasePostCount)
	}
}

// assertReconciles checks TotalPosts equals the sum of each breakdown and of
// the phase counts plus unassigned.
func assertReconciles(t *testing.T, ov *Overview) {
	t.Helper()
	sum := func(bs []Bucket) int {
		n := 0
		for _, b := range bs {
			n += b.Count
		}
		return n
	}
	if got := sum(ov.Distribution.ByStatus); got != ov.TotalPosts {
		t.Fatalf("byStatus sum = %d, want %d", got, ov.TotalPosts)
	}
	if got := sum(ov.Distribution.ByPlatform); got != ov.TotalPosts {
		t.Fatalf("byPlatform sum = %d, want %d", got, ov.TotalPosts)
	}
	if got := sum(ov.Distribution.ByContentType); got != ov.TotalPosts {
		t.Fatalf("byContentType sum = %d, want %d", got, ov.TotalPosts)
	}
	phaseSum := ov.Distribution.UnassignedPhasePostCount
	for _, p := range ov.Phases {
		phaseSum += p.PostCount
	}
	if phaseSum != ov.TotalPosts {
		t.Fatalf("phase counts + unassigned = %d, want %d", phaseSum, ov.TotalPosts)
	}
}

// goalCampaign builds a minimal campaign carrying only the goal-relevant fields.
func goalCampaign(count int, cadence string, start, end time.Time) *models.Campaign {
	return &models.Campaign{
		EstimatedPostCount: &count,
		GoalCadence:        cadence,
		StartDate:          new(start),
		EndDate:            new(end),
	}
}

func TestBuildGoalProgress_WeeklyBucketsAndTotals(t *testing.T) {
	c := goalCampaign(2, "week",
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC)) // 2 weeks
	posts := []models.Post{
		{ID: "1", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 2))},                 // week 1
		{ID: "2", Status: models.PostStatusScheduledForManualPublish, ScheduledAt: new(dateUTC(2026, 6, 3))}, // week 1
		{ID: "3", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 6, 9))},                 // week 2
		{ID: "4", Status: models.PostStatusDraft, ScheduledAt: new(dateUTC(2026, 6, 2))},                     // not committed
		{ID: "5", Status: models.PostStatusScheduled, ScheduledAt: nil},                                      // no date
	}

	gp := buildGoalProgress(c, posts, testNow)
	if gp == nil {
		t.Fatal("expected goal progress, got nil")
	}
	if gp.Cadence != "week" || gp.PostsPerPeriod != 2 || *gp.Periods != 2 || *gp.TotalTarget != 4 {
		t.Fatalf("header = %+v, want week/2/2/4", gp)
	}
	if gp.TotalAchieved != 3 || gp.Reached || gp.Percent != 75 {
		t.Fatalf("totals: achieved=%d reached=%v pct=%d, want 3/false/75", gp.TotalAchieved, gp.Reached, gp.Percent)
	}
	if len(gp.Buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(gp.Buckets))
	}
	if gp.Buckets[0].Achieved != 2 || !gp.Buckets[0].Reached || gp.Buckets[0].Label != "Week 1" {
		t.Fatalf("week 1 bucket = %+v, want achieved 2 reached", gp.Buckets[0])
	}
	if gp.Buckets[1].Achieved != 1 || gp.Buckets[1].Reached {
		t.Fatalf("week 2 bucket = %+v, want achieved 1 not reached", gp.Buckets[1])
	}
	if gp.Streak != 0 {
		t.Fatalf("streak = %d, want 0 (last period missed)", gp.Streak)
	}
}

func TestBuildGoalProgress_StreakAndReached(t *testing.T) {
	c := goalCampaign(2, "week",
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC))
	posts := []models.Post{
		{ID: "1", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 2))},
		{ID: "2", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 6, 4))},
		{ID: "3", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 9))},
		{ID: "4", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 12))},
	}
	gp := buildGoalProgress(c, posts, testNow)
	if gp.TotalAchieved != 4 || !gp.Reached || gp.Percent != 100 {
		t.Fatalf("totals: achieved=%d reached=%v pct=%d, want 4/true/100", gp.TotalAchieved, gp.Reached, gp.Percent)
	}
	if gp.Streak != 2 {
		t.Fatalf("streak = %d, want 2 (both periods reached)", gp.Streak)
	}
}

func TestBuildGoalProgress_MissingDates(t *testing.T) {
	count := 3
	c := &models.Campaign{EstimatedPostCount: &count, GoalCadence: "month"} // no dates
	posts := []models.Post{
		{ID: "1", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 2))}, // committed + dated → counts
		{ID: "2", Status: models.PostStatusPublished, ScheduledAt: nil},                      // committed but undated → excluded
		{ID: "3", Status: models.PostStatusDraft},                                            // not committed → ignored
	}
	gp := buildGoalProgress(c, posts, testNow)
	if gp == nil {
		t.Fatal("expected goal progress with missing dates, got nil")
	}
	if *gp.Periods != 1 || *gp.TotalTarget != 3 {
		t.Fatalf("periods=%d target=%d, want 1/3", *gp.Periods, *gp.TotalTarget)
	}
	if len(gp.Buckets) != 0 {
		t.Fatalf("no dates → no buckets, got %d", len(gp.Buckets))
	}
	if gp.TotalAchieved != 1 || gp.Reached {
		t.Fatalf("achieved=%d reached=%v, want 1/false", gp.TotalAchieved, gp.Reached)
	}
}

func TestBuildGoalProgress_CurrentPeriodSplitsPublishedFromScheduled(t *testing.T) {
	c := goalCampaign(3, "week",
		time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 14, 0, 0, 0, 0, time.UTC))
	posts := []models.Post{
		{ID: "1", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 6, 8))},  // week 2
		{ID: "2", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 6, 12))}, // week 2
		{ID: "3", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 6, 2))},  // week 1
		{ID: "4", Status: models.PostStatusDraft, ScheduledAt: new(dateUTC(2026, 6, 11))},     // not committed
	}
	gp := buildGoalProgress(c, posts, testNow)
	cur := gp.Current
	if cur == nil || cur.Index != 2 || cur.Label != "Week 2" || cur.Target != 3 || cur.Published != 1 || cur.Scheduled != 1 || cur.Reached {
		t.Fatalf("current = %+v, want week 2 with 1 published, 1 scheduled of 3", cur)
	}
	if gp.PublishedTotal != 2 || gp.OpenEnded {
		t.Fatalf("publishedTotal=%d openEnded=%v, want 2/false", gp.PublishedTotal, gp.OpenEnded)
	}
	if after := buildGoalProgress(c, posts, dateUTC(2026, 6, 20)); after.Current != nil {
		t.Fatalf("after the campaign ends current = %+v, want nil", after.Current)
	}
}

func TestBuildGoalProgress_OpenEnded(t *testing.T) {
	count := 5
	c := &models.Campaign{EstimatedPostCount: &count, GoalCadence: "week", StartDate: new(time.Date(2026, 4, 18, 0, 0, 0, 0, time.UTC))}
	now := dateUTC(2026, 5, 3) // day 16: week 3, May 2 – May 8
	posts := []models.Post{
		{ID: "1", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 4, 20))}, // week 1
		{ID: "2", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 5, 2))},  // week 3
		{ID: "3", Status: models.PostStatusPublished, ScheduledAt: new(dateUTC(2026, 5, 3))},  // week 3
		{ID: "4", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 5, 6))},  // week 3
		{ID: "5", Status: models.PostStatusScheduled, ScheduledAt: new(dateUTC(2026, 5, 20))}, // past the current week
	}
	gp := buildGoalProgress(c, posts, now)
	if !gp.OpenEnded || gp.Periods != nil || gp.TotalTarget != nil {
		t.Fatalf("header = open %v periods %v target %v, want open with null totals", gp.OpenEnded, gp.Periods, gp.TotalTarget)
	}
	if len(gp.Buckets) != 3 || !gp.Buckets[2].End.Equal(time.Date(2026, 5, 9, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("buckets = %+v, want weeks 1..3 with week 3 whole", gp.Buckets)
	}
	cur := gp.Current
	if cur == nil || cur.Index != 3 || cur.Published != 2 || cur.Scheduled != 1 || cur.Reached {
		t.Fatalf("current = %+v, want week 3 with 2 published, 1 scheduled", cur)
	}
	if gp.Reached || gp.Percent != 60 {
		t.Fatalf("reached=%v percent=%d, want the current week's false/60", gp.Reached, gp.Percent)
	}
	if gp.PublishedTotal != 3 || gp.TotalAchieved != 4 {
		t.Fatalf("publishedTotal=%d achieved=%d, want 3/4 (the post after this week isn't achieved yet)", gp.PublishedTotal, gp.TotalAchieved)
	}

	before := buildGoalProgress(c, posts, dateUTC(2026, 4, 9))
	if before.Current != nil || len(before.Buckets) != 0 || before.Reached || before.Percent != 0 || before.TotalAchieved != 0 {
		t.Fatalf("before launch = %+v, want no current period, buckets or achieved posts", before)
	}
}

func TestBuildOverview_OpenEndedSinglePhaseHasNoPhaseEnd(t *testing.T) {
	c := &models.Campaign{
		StartDate:    new(time.Date(2026, 4, 18, 0, 0, 0, 0, time.UTC)),
		CampaignType: &models.CampaignType{Phases: []models.CampaignTypePhase{{ID: "always", Name: "Always on", Sequence: 1}}},
	}
	ov := buildOverview(c, nil, nil, testNow)
	if len(ov.Phases) != 1 || ov.Phases[0].StartDate == nil || *ov.Phases[0].StartDate != "2026-04-18" || ov.Phases[0].EndDate != nil {
		t.Fatalf("phases = %+v, want one phase from 2026-04-18 with no end", ov.Phases)
	}
}

func TestBuildGoalProgress_NoGoalWhenCountUnset(t *testing.T) {
	if gp := buildGoalProgress(sampleCampaign(), nil, testNow); gp != nil {
		t.Fatalf("expected nil goal when estimated_post_count is unset, got %+v", gp)
	}
}
