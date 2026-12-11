package calendarcheck

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func at(s string) *time.Time {
	t, _ := time.Parse("2006-01-02T15:04", s)
	return &t
}

func campaign() *models.Campaign {
	start, end := at("2026-12-01T00:00"), at("2026-12-31T00:00")
	// Weekdays only.
	return &models.Campaign{ID: "c", StartDate: start, EndDate: end,
		PublishingDays: models.StringSlice{"mon", "tue", "wed", "thu", "fri"}}
}

func codes(fs []Finding) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.Code
	}
	return out
}

func find(fs []Finding, code string) *Finding {
	for i := range fs {
		if fs[i].Code == code {
			return &fs[i]
		}
	}
	return nil
}

func TestCheck(t *testing.T) {
	now := *at("2026-12-01T08:00")
	posts := []models.Post{
		// Outside the campaign, and movable.
		{ID: "late", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2027-01-04T09:00")},
		// A Saturday.
		{ID: "sat", Status: models.PostStatusReadyForPublish, PlatformID: "li", ScheduledAt: at("2026-12-05T09:00")},
		// Three LinkedIn posts on one day.
		{ID: "c1", Status: models.PostStatusReadyForPublish, PlatformID: "li", ScheduledAt: at("2026-12-08T09:00")},
		{ID: "c2", Status: models.PostStatusReadyForPublish, PlatformID: "li", ScheduledAt: at("2026-12-08T12:00")},
		{ID: "c3", Status: models.PostStatusScheduled, PlatformID: "li", ScheduledAt: at("2026-12-08T15:00")},
		// Due soon: unwritten, and not ready.
		{ID: "theses", Title: "Theses", Status: models.PostStatusPlanned, PlatformID: "x", ScheduledAt: at("2026-12-02T09:00")},
		{ID: "draft", Title: "Draft", Status: models.PostStatusDraft, PlatformID: "x", ScheduledAt: at("2026-12-03T09:00")},
		// Scheduled outside the window but committed: not movable, not flagged.
		{ID: "committed", Status: models.PostStatusScheduled, PlatformID: "x", ScheduledAt: at("2026-11-20T09:00")},
		// Published: in no finding, but it fills its day.
		{ID: "pub", Status: models.PostStatusPublished, PlatformID: "x", ScheduledAt: at("2026-12-12T09:00")},
	}
	got := Check(campaign(), posts, nil, now)

	want := []string{CodeUnwrittenSoon, CodeNotReadySoon, CodeOutsideWindow, CodeDisabledDay, CodeCrowdedDay, CodeGap}
	if !slices.Equal(codes(got), want) {
		t.Fatalf("codes = %v, want %v", codes(got), want)
	}
	if f := find(got, CodeOutsideWindow); !slices.Equal(f.PostIDs, []string{"late"}) || f.Fixes[0].Kind != FixRedistribute {
		t.Fatalf("outside = %+v", f)
	}
	if f := find(got, CodeOutsideWindow); f.Detail != "Set for Mon 4 Jan; the campaign runs 1 Dec to 31 Dec." {
		t.Fatalf("outside detail = %q", f.Detail)
	}
	if f := find(got, CodeDisabledDay); !slices.Equal(f.PostIDs, []string{"sat"}) || f.Detail != "The campaign doesn't publish on Saturdays." {
		t.Fatalf("disabled day = %+v", f)
	}
	if f := find(got, CodeGap); f.Detail != "19 days with nothing on the calendar; the longest quiet the check lets pass is 7 days." {
		t.Fatalf("gap detail = %q", f.Detail)
	}
	if f := find(got, CodeCrowdedDay); !slices.Equal(f.PostIDs, []string{"c1", "c2", "c3"}) {
		t.Fatalf("crowded = %+v", f)
	}
	if f := find(got, CodeUnwrittenSoon); f.Fixes[0].Kind != FixOpenPost || f.Fixes[0].PostID != "theses" {
		t.Fatalf("unwritten = %+v", f)
	}
	// The silence after the published post on the 12th; the four days
	// before it are too few to be one.
	if f := find(got, CodeGap); f.Severity != SeverityInfo || f.Fixes[0].From != "2026-12-13" || f.Fixes[0].To != "2026-12-31" {
		t.Fatalf("gap = %+v", f)
	}

	// Keys are stable for the same posts, and differ with them.
	again := Check(campaign(), posts, nil, now)
	if again[0].Key != got[0].Key {
		t.Fatal("the same finding got another key")
	}
	if find(got, CodeCrowdedDay).Key == find(got, CodeOutsideWindow).Key {
		t.Fatal("two findings share a key")
	}
}

// The campaign's dates are calendar dates, not instants in its timezone.
func TestCheck_LocalCampaignKeepsItsDates(t *testing.T) {
	c := campaign()
	c.Timezone = "America/Los_Angeles"
	posts := []models.Post{
		// 09:00 in Los Angeles on Tue 1 and Thu 31 December.
		{ID: "first", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-01T17:00")},
		{ID: "last", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-31T17:00")},
	}
	got := Check(c, posts, nil, *at("2026-11-01T00:00"))
	if f := find(got, CodeOutsideWindow); f != nil {
		t.Fatalf("a post on the campaign's last day is flagged outside: %+v", f)
	}
	if f := find(got, CodeGap); f == nil || f.Fixes[0].From != "2026-12-02" || f.Fixes[0].To != "2026-12-30" {
		t.Fatalf("gap = %+v", f)
	}
}

// A silence is what went out before today and what is planned from today;
// one is reported only from today, and keeps its key as today moves.
func TestCheck_GapsFromToday(t *testing.T) {
	post := func(id string, s models.PostStatus, date string) models.Post {
		return models.Post{ID: id, Status: s, PlatformID: "li", ScheduledAt: at(date + "T09:00")}
	}
	ahead := []models.Post{
		post("a1", models.PostStatusDraft, "2026-12-22"),
		post("a2", models.PostStatusDraft, "2026-12-27"),
		post("a3", models.PostStatusDraft, "2026-12-31"),
	}
	gapAt := func(posts []models.Post, now string) *Finding {
		return find(Check(campaign(), posts, nil, *at(now + "T08:00")), CodeGap)
	}

	// Nothing until the 13th, all of it past.
	past := append([]models.Post{post("p1", models.PostStatusPublished, "2026-12-13"), post("p2", models.PostStatusScheduled, "2026-12-18")}, ahead...)
	if f := gapAt(past, "2026-12-20"); f != nil {
		t.Fatalf("a past silence = %+v", f)
	}

	// Published every few days fills the days they went out.
	var published []models.Post
	for _, d := range []string{"2026-12-01", "2026-12-05", "2026-12-09", "2026-12-13", "2026-12-17"} {
		published = append(published, post("pub"+d, models.PostStatusPublished, d))
	}
	if f := gapAt(append(published, ahead...), "2026-12-20"); f != nil {
		t.Fatalf("published posts left a silence = %+v", f)
	}

	// A post that failed or never got ready fills nothing before today: the
	// silence since the 1st runs to the 21st, reported from today.
	quiet := append([]models.Post{
		post("first", models.PostStatusPublished, "2026-12-01"),
		post("failed", models.PostStatusFailed, "2026-12-05"),
		post("stale", models.PostStatusDraft, "2026-12-15"),
	}, ahead...)
	f := gapAt(quiet, "2026-12-20")
	if f == nil || f.Message != "nothing is planned from 20 Dec to 21 Dec" || f.Fixes[0].From != "2026-12-20" || f.Fixes[0].To != "2026-12-21" {
		t.Fatalf("gap = %+v", f)
	}
	if f.Detail != "The calendar is empty from 2 Dec to 21 Dec, 20 days; the longest quiet the check lets pass is 7 days." {
		t.Fatalf("gap detail = %q", f.Detail)
	}

	// Quiet from 5 days ago to 10 days ahead: reported from today, under the
	// key it had before it began.
	running := []models.Post{post("went", models.PostStatusPublished, "2026-12-09"), post("next", models.PostStatusDraft, "2026-12-26"), post("last", models.PostStatusDraft, "2026-12-31")}
	f = gapAt(running, "2026-12-15")
	if f == nil || f.Message != "nothing is planned from 15 Dec to 25 Dec" || f.Fixes[0].From != "2026-12-15" || f.Fixes[0].To != "2026-12-25" {
		t.Fatalf("gap = %+v", f)
	}
	before, yesterday := gapAt(running, "2026-12-10"), gapAt(running, "2026-12-14")
	if before.Fixes[0].From != "2026-12-10" || before.Key != f.Key || yesterday.Key != f.Key {
		t.Fatalf("keys moved with today: %s, %s, %s", before.Key, yesterday.Key, f.Key)
	}
	// Cut to a week on screen, it keeps the whole silence in its detail.
	in, _ := Within([]Finding{*f}, *at("2026-12-14T00:00"), *at("2026-12-20T00:00"), nil)
	if len(in) != 1 || in[0].Message != "nothing is planned from 15 Dec to 20 Dec" || !strings.HasPrefix(in[0].Detail, "The calendar is empty from 10 Dec to 25 Dec, 16 days") {
		t.Fatalf("cut = %+v", in)
	}
	// A week before today has no part of it.
	if in, _ = Within([]Finding{*f}, *at("2026-12-07T00:00"), *at("2026-12-13T00:00"), nil); len(in) != 0 {
		t.Fatalf("a past week = %+v", in)
	}

	// Once the campaign is over, nothing is left to plan.
	if f := gapAt(nil, "2027-01-05"); f != nil {
		t.Fatalf("an ended campaign = %+v", f)
	}
}

// A day crowded only with scheduled posts is reported without a fix a
// redistribution can't make.
func TestCheck_ImmovableCrowdHasNoFix(t *testing.T) {
	posts := []models.Post{
		{ID: "s1", Status: models.PostStatusScheduled, PlatformID: "li", ScheduledAt: at("2026-12-08T09:00")},
		{ID: "s2", Status: models.PostStatusScheduled, PlatformID: "li", ScheduledAt: at("2026-12-08T12:00")},
		{ID: "s3", Status: models.PostStatusScheduled, PlatformID: "li", ScheduledAt: at("2026-12-08T15:00")},
	}
	f := find(Check(campaign(), posts, nil, *at("2026-11-01T00:00")), CodeCrowdedDay)
	if f == nil || len(f.Fixes) != 0 || !strings.Contains(f.Message, "reschedule one by hand") {
		t.Fatalf("crowded = %+v", f)
	}
}

// Findings of one code get a key each, stable across checks and distinct
// across campaigns.
func TestCheck_KeysPerFinding(t *testing.T) {
	posts := []models.Post{
		{ID: "a1", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-01T09:00")},
		{ID: "a2", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-01T10:00")},
		{ID: "a3", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-01T11:00")},
		{ID: "b1", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-15T09:00")},
		{ID: "b2", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-15T10:00")},
		{ID: "b3", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-12-15T11:00")},
	}
	now := *at("2026-11-01T00:00")
	keys := func(fs []Finding, code string) []string {
		var out []string
		for _, f := range fs {
			if f.Code == code {
				out = append(out, f.Key)
			}
		}
		return out
	}
	got := Check(campaign(), posts, nil, now)
	for _, code := range []string{CodeCrowdedDay, CodeGap} {
		ks := keys(got, code)
		if len(ks) != 2 || ks[0] == ks[1] {
			t.Fatalf("%s keys = %v, want two distinct", code, ks)
		}
		if again := keys(Check(campaign(), posts, nil, now), code); !slices.Equal(again, ks) {
			t.Fatalf("%s keys changed across checks: %v, then %v", code, ks, again)
		}
	}
	other := campaign()
	other.ID = "other"
	if slices.Equal(keys(Check(other, posts, nil, now), CodeGap), keys(got, CodeGap)) {
		t.Fatal("another campaign's gaps share the keys")
	}
}

// A campaign with no end date is read from its start through the horizon a
// plan covers: a post long after today isn't outside it, one before the
// start is, and the trailing silence keeps its key as today moves on.
func TestCheck_OpenEndedCampaign(t *testing.T) {
	c := &models.Campaign{ID: "c", StartDate: at("2026-12-01T00:00"), GoalCadence: "week"}
	posts := []models.Post{
		{ID: "early", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2026-11-20T09:00")},
		{ID: "far", Status: models.PostStatusDraft, PlatformID: "li", ScheduledAt: at("2027-06-01T09:00")},
		{ID: "pub", Status: models.PostStatusPublished, PlatformID: "li", ScheduledAt: at("2026-12-09T09:00")},
	}
	got := Check(c, posts, nil, *at("2026-12-10T08:00"))
	out := find(got, CodeOutsideWindow)
	if out == nil || !slices.Equal(out.PostIDs, []string{"early"}) || !strings.Contains(out.Message, "before the campaign starts") {
		t.Fatalf("outside = %+v, want only the post before the start", out)
	}

	// Nothing planned from today through four weeks on.
	gap := find(got, CodeGap)
	if gap == nil || gap.Fixes[0].From != "2026-12-10" || gap.Fixes[0].To != "2027-01-06" {
		t.Fatalf("gap = %+v, want today to the horizon's end", gap)
	}
	tomorrow := find(Check(c, posts, nil, *at("2026-12-11T08:00")), CodeGap)
	if tomorrow == nil || tomorrow.Key != gap.Key {
		t.Fatalf("the trailing silence's key moved with today: %v vs %s", tomorrow, gap.Key)
	}
}

func TestCheck_UndatedCampaign(t *testing.T) {
	c := &models.Campaign{ID: "c"}
	got := Check(c, []models.Post{{ID: "p", Status: models.PostStatusDraft, ScheduledAt: at("2026-12-05T09:00")}}, nil, *at("2026-01-01T00:00"))
	if len(got) != 0 {
		t.Fatalf("an undated campaign with every day enabled = %v", codes(got))
	}
}

// A week of a long campaign keeps only what is about that week: its posts,
// the silence cut to its days with the fix and key of the whole one, and
// the month it falls in; the later months are left out.
func TestWithin(t *testing.T) {
	c := &models.Campaign{ID: "c", StartDate: at("2026-12-01T00:00"), EndDate: at("2027-03-31T00:00"),
		EstimatedPostCount: new(5), GoalCadence: "month"}
	posts := []models.Post{
		{ID: "s", Status: models.PostStatusScheduled, PlatformID: "li", ScheduledAt: at("2026-12-01T09:00")},
		{ID: "d", Title: "Draft", Status: models.PostStatusDraft, PlatformID: "x", ScheduledAt: at("2026-12-03T09:00")},
	}
	all := Check(c, posts, nil, *at("2026-12-01T08:00"))
	from, to := *at("2026-11-30T00:00"), *at("2026-12-06T00:00")

	in, out := Within(all, from, to, nil)
	if got := codes(in); !slices.Equal(got, []string{CodeNotReadySoon, CodeGap, CodeGoalShort}) {
		t.Fatalf("in = %v", got)
	}
	if got := codes(out); !slices.Equal(got, []string{CodeGoalShort, CodeGoalShort, CodeGoalShort}) {
		t.Fatalf("out = %v", got)
	}
	gap, whole := find(in, CodeGap), find(all, CodeGap)
	if gap.Message != "nothing is planned from 4 Dec to 6 Dec" || !strings.HasPrefix(gap.Detail, "The calendar is empty from 4 Dec to 31 Mar, 118 days") {
		t.Fatalf("gap = %q / %q", gap.Message, gap.Detail)
	}
	if fx := gap.Fixes[0]; fx.From != "2026-12-04" || fx.To != "2026-12-06" {
		t.Fatalf("gap fix = %+v", fx)
	}
	if gap.Key != whole.Key || whole.Fixes[0].To != "2027-03-31" || whole.Message != "nothing is planned from 4 Dec to 31 Mar" {
		t.Fatalf("whole gap changed: %+v", whole)
	}
	if goal := find(in, CodeGoalShort); !strings.HasPrefix(goal.Message, "Dec 2026 has 2 of the 5") {
		t.Fatalf("goal = %q", goal.Message)
	}

	// A post the screen's filter hides is off view, though dated in the
	// week, and isn't about other days either.
	everyPost := func(string) bool { return true }
	in, out = Within(all, from, to, &Screen{InDays: everyPost, Shown: func(id string) bool { return id != "d" }})
	if find(in, CodeNotReadySoon) != nil || find(out, CodeNotReadySoon) != nil {
		t.Fatalf("hidden post: in %v, out %v", codes(in), codes(out))
	}

	// The screen says which posts are on its days, in its timezone, not
	// their campaign dates: a post a day later in the campaign's timezone is
	// still on view, and one on the screen's next day is about other days
	// even when its campaign date is in the week.
	later := []Finding{{Code: CodeNotReadySoon, Posts: []PostRef{{ID: "later", Date: "2026-12-07"}}}}
	if in, _ = Within(later, from, to, &Screen{InDays: everyPost, Shown: everyPost}); len(in) != 1 {
		t.Fatal("a post on screen is left out by its campaign date")
	}
	if in, out = Within(later, from, to, nil); len(in) != 0 || len(out) != 1 {
		t.Fatalf("by campaign date: in %v, out %v", codes(in), codes(out))
	}
	nextDay := []Finding{{Code: CodeNotReadySoon, Posts: []PostRef{{ID: "next", Date: "2026-12-06"}}}}
	none := func(string) bool { return false }
	if in, out = Within(nextDay, from, to, &Screen{InDays: none, Shown: none}); len(in) != 0 || len(out) != 1 {
		t.Fatalf("on the screen's next day: in %v, out %v", codes(in), codes(out))
	}

	// A silence inside the days is left whole.
	in, _ = Within(all, from, *at("2027-04-30T00:00"), nil)
	if gap := find(in, CodeGap); gap.Message != whole.Message || gap.Fixes[0].To != "2027-03-31" {
		t.Fatalf("whole gap cut: %+v", gap)
	}
}
