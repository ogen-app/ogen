// Package calendarcheck finds what is wrong with a campaign's calendar,
// deterministically: posts outside the campaign's dates or on days it doesn't
// publish, crowded days and slots, long silences, periods short of the goal,
// posts due soon that aren't written or ready, posts of a type the campaign
// no longer includes or on a platform it no longer targets, and posts from
// one idea or source published close
// together. Each finding names the posts and how it can be fixed, so the
// assistant offers the repair rather than only reporting the problem.
package calendarcheck

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/reschedule"
	"github.com/ogen-app/ogen/src/usecase/scheduling"
)

// Thresholds of the checks.
const (
	// CrowdedPerDay is how many posts one platform may have on one day.
	CrowdedPerDay = 2
	// GapDays is the longest silence inside the campaign before it is one.
	GapDays = 7
	// DueSoonDays is how close a publish date is "soon".
	DueSoonDays = 3
	// SameIdeaDays is how far apart two posts from one idea must be on one
	// platform.
	SameIdeaDays = 7
	// SameSourceDays is how far apart two posts from one source must be on
	// one platform.
	SameSourceDays = 2
	// SlotMinutes is the least time between two posts to one account; a
	// campaign's wider spread widens it.
	SlotMinutes = 30
	// ConvertTypes caps the post types a finding offers to convert to.
	ConvertTypes = 3
	// MoveSlots caps the free days a move of one post offers to choose from.
	MoveSlots = 3
)

// Codes of the findings.
const (
	CodeOutsideWindow = "outside_window"
	CodeDisabledDay   = "disabled_day"
	CodeCrowdedDay    = "crowded_day"
	CodeGap           = "gap"
	CodeUnwrittenSoon = "unwritten_soon"
	CodeNotReadySoon  = "not_ready_soon"
	// CodePostTypeNotAllowed is posts of a type the campaign no longer
	// includes on their platform.
	CodePostTypeNotAllowed = "post_type_not_allowed"
	// CodePlatformNotTargeted is posts on a platform the campaign no longer
	// targets.
	CodePlatformNotTargeted = "platform_not_targeted"
	CodeSameIdea            = "same_idea_close"
	CodeSameSource          = "same_source_close"
	CodeCrowdedSlot         = "crowded_slot"
	// CodeGoalShort is a goal period with fewer posts than the goal asks.
	CodeGoalShort = "goal_short"
	// CodeGoalOver is a goal period with well over the goal's posts.
	CodeGoalOver = "goal_over"
)

// Severity orders findings: warnings first.
type Severity string

const (
	SeverityWarning Severity = "warning"
	SeverityInfo    Severity = "info"
)

// FixKind names how a finding is repaired.
type FixKind string

const (
	// FixRedistribute evens the campaign's movable posts out over its dates.
	FixRedistribute FixKind = "redistribute"
	// FixPlanWindow plans ideas for an empty stretch.
	FixPlanWindow FixKind = "plan_window"
	// FixOpenPost opens a post to finish it.
	FixOpenPost FixKind = "open_post"
	// FixMovePost moves one post to another day.
	FixMovePost FixKind = "move_post"
	// FixEnablePostType allows a post type on a platform of the campaign
	// again.
	FixEnablePostType FixKind = "enable_post_type"
	// FixEnablePlatform adds a platform back to the campaign.
	FixEnablePlatform FixKind = "enable_platform"
	// FixConvertPostType changes posts to another post type.
	FixConvertPostType FixKind = "convert_post_type"
	// FixUnschedule takes posts off the calendar.
	FixUnschedule FixKind = "unschedule"
	// FixDelete deletes posts.
	FixDelete FixKind = "delete"
)

// Fix is one way to repair a finding.
type Fix struct {
	Kind  FixKind `json:"kind"`
	Title string  `json:"title"`
	// PostID is the post an open_post fix opens or a move_post fix moves.
	PostID string `json:"postId,omitempty"`
	// PostIDs are the posts a convert, unschedule or delete fix changes.
	PostIDs []string `json:"postIds,omitempty"`
	// From and To bound a plan_window fix, YYYY-MM-DD; a move_post fix
	// moves its post from one day to the other.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
	// Slots are the free days a move_post fix can move its post to,
	// YYYY-MM-DD, nearest first; To is the first.
	Slots []string `json:"slots,omitempty"`
	// Count is how many ideas a plan_window fix plans; zero leaves it to
	// the planner.
	Count int `json:"count,omitzero"`
	// PlatformID and PostType are the type an enable_post_type fix allows,
	// or the type a convert_post_type fix converts to (PostType only).
	PlatformID string `json:"platformId,omitempty"`
	PostType   string `json:"postType,omitempty"`
}

// Finding is one problem with the calendar.
type Finding struct {
	// Key identifies the finding across checks, so a dismissed one stays
	// dismissed while its posts are the same.
	Key      string   `json:"key"`
	Code     string   `json:"code"`
	Severity Severity `json:"severity"`
	Message  string   `json:"message"`
	// Detail says more under the message: what the finding will cost, or
	// the rule it breaks.
	Detail string `json:"detail,omitempty"`
	// BlocksPublishing marks a finding whose posts will be refused when
	// they publish, as against one that is only worth a look.
	BlocksPublishing bool     `json:"blocksPublishing,omitzero"`
	PostIDs          []string `json:"postIds,omitempty"`
	// Posts are PostIDs' posts with their titles and days, in that order.
	Posts []PostRef `json:"posts,omitempty"`
	// Ideas are, on a same_idea_close finding, the ideas its posts share, in
	// the earlier post's order.
	Ideas []models.LinkedIdea `json:"ideas,omitempty"`
	Fixes []Fix               `json:"fixes"`
	// scope tells apart findings of one code over the same posts, such as
	// the goal's periods, in the key.
	scope string
	// from and to are the days a gap or a goal period covers, both
	// included; zero on a finding about posts.
	from, to time.Time
	// since is a gap's first quiet day: before from when the silence began
	// before today.
	since time.Time
}

// PostRef is a finding's post: its title, and its day in the campaign's
// timezone, YYYY-MM-DD, when it is dated.
type PostRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Date  string `json:"date,omitempty"`
}

// Check returns the campaign's calendar findings, warnings first. ideas
// maps a post to the ideas it was made from, in order. now is the clock
// "soon" and the silences read; a post's date is its day in the campaign's
// timezone, and the campaign's start and end are calendar dates already.
func Check(c *models.Campaign, posts []models.Post, ideas map[string][]models.LinkedIdea, now time.Time) []Finding {
	loc := Location(c)
	day := func(t time.Time) time.Time {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	out := dateChecks(c, posts, day, day(now))
	cal := newCalendar(c, posts, day, day(now))
	out = append(out, postTypes(c, posts)...)
	out = append(out, offPlatform(c, posts)...)
	out = append(out, cal.closeTogether(ideas)...)
	out = append(out, cal.crowdedSlots()...)
	out = append(out, cal.goal()...)
	byID := make(map[string]*models.Post, len(posts))
	for i := range posts {
		byID[posts[i].ID] = &posts[i]
	}
	for i := range out {
		f := &out[i]
		f.Key = key(c.ID, f.Code, f.PostIDs, f.Fixes, f.scope)
		for _, id := range f.PostIDs {
			if p := byID[id]; p != nil {
				ref := PostRef{ID: id, Title: p.Title}
				if p.ScheduledAt != nil {
					ref.Date = day(*p.ScheduledAt).Format(time.DateOnly)
				}
				f.Posts = append(f.Posts, ref)
			}
		}
	}
	slices.SortStableFunc(out, bySeverity)
	return out
}

// Screen is what the calendar on screen draws, read in its own timezone:
// InDays says which posts are dated on its days, Shown which of those its
// filter shows.
type Screen struct {
	InDays, Shown func(id string) bool
}

// Within splits Check's findings into those about the days from..to, both
// included, and those about other days, each in order. A finding about
// posts is about the days when one of its posts is on view: screen says
// which are; nil has the posts dated in the days, in the campaign's
// timezone, on view. A finding whose posts are on the days but none on
// view, hidden by the screen's filter, is in neither. A gap or goal period
// is about the days when it overlaps them. A gap is cut to the days, its
// fix too, and keeps its key, so dismissing either one dismisses both.
func Within(fs []Finding, from, to time.Time, screen *Screen) (in, out []Finding) {
	first, last := from.Format(time.DateOnly), to.Format(time.DateOnly)
	inDays := func(p PostRef) bool { return p.Date != "" && p.Date >= first && p.Date <= last }
	onView := inDays
	if screen != nil {
		inDays = func(p PostRef) bool { return screen.InDays(p.ID) }
		onView = func(p PostRef) bool { return screen.Shown(p.ID) }
	}
	for _, f := range fs {
		switch {
		case f.from.IsZero() && slices.ContainsFunc(f.Posts, onView):
			in = append(in, f)
		case f.from.IsZero() && slices.ContainsFunc(f.Posts, inDays):
			// Hidden by the screen's filter: not about other days either.
		case f.from.IsZero(), f.to.Before(from), f.from.After(to):
			out = append(out, f)
		case f.Code == CodeGap:
			in = append(in, cutGap(f, from, to))
		default:
			in = append(in, f)
		}
	}
	return in, out
}

// cutGap is a gap cut to the days from..to it overlaps; its detail keeps
// the whole silence.
func cutGap(f Finding, from, to time.Time) Finding {
	a, b := later(f.from, from), f.to
	if to.Before(b) {
		b = to
	}
	if a.Equal(f.from) && b.Equal(f.to) {
		return f
	}
	f.Message = gapMessage(a, b)
	f.Detail = quietFor(f.since, f.to)
	f.Fixes = slices.Clone(f.Fixes)
	for i := range f.Fixes {
		if f.Fixes[i].Kind == FixPlanWindow {
			f.Fixes[i].From, f.Fixes[i].To = a.Format(time.DateOnly), b.Format(time.DateOnly)
		}
	}
	return f
}

// dateChecks are the findings about the posts' dates: due soon and not
// ready, outside the campaign, on a day it doesn't publish, crowded days,
// and silences. A silence is the campaign's days with nothing gone out
// before today and nothing planned from today on; one longer than GapDays
// is reported from today, as only those days can still be filled.
func dateChecks(c *models.Campaign, posts []models.Post, day func(time.Time) time.Time, today time.Time) []Finding {
	var out []Finding
	redistribute := Fix{Kind: FixRedistribute, Title: "Even out the calendar"}

	s := spanOf(c, today)
	start, end := s.start, s.end
	enabled := scheduling.EnabledWeekdays(c.PublishingDays)

	var outside, offDay []string
	var outsideDays []time.Time
	offWeekdays := map[time.Weekday]bool{}
	crowd := map[string][]string{}
	// movableCrowd marks the crowded days holding a post a redistribution
	// can move.
	movableCrowd := map[string]bool{}
	var filled []time.Time
	for _, p := range posts {
		if p.ScheduledAt == nil {
			continue
		}
		d := day(*p.ScheduledAt)
		if !d.Before(today) || wentOut(p.Status) {
			filled = append(filled, d)
		}
		if p.Status == models.PostStatusPublished {
			continue
		}
		movable := reschedule.Eligible(p.Status)
		if s.dated && movable && (d.Before(start) || !s.open && d.After(end)) {
			outside = append(outside, p.ID)
			outsideDays = append(outsideDays, d)
		}
		if movable && len(enabled) > 0 && !enabled[d.Weekday()] {
			offDay = append(offDay, p.ID)
			offWeekdays[d.Weekday()] = true
		}
		k := p.PlatformID + "|" + d.Format(time.DateOnly)
		crowd[k] = append(crowd[k], p.ID)
		movableCrowd[k] = movableCrowd[k] || movable

		if f, ok := dueSoon(p, d, today); ok {
			out = append(out, f)
		}
	}
	if len(outside) > 0 {
		f := Finding{Code: CodeOutsideWindow, Severity: SeverityWarning, PostIDs: sorted(outside),
			Message: fmt.Sprintf("%d post(s) are dated outside the campaign (%s to %s)", len(outside), start.Format("2 Jan"), end.Format("2 Jan")),
			Detail:  fmt.Sprintf("Set for %s; the campaign runs %s to %s.", dayList(outsideDays), start.Format("2 Jan"), end.Format("2 Jan")),
			Fixes:   []Fix{redistribute}}
		if s.open {
			f.Message = fmt.Sprintf("%d post(s) are dated before the campaign starts (%s)", len(outside), start.Format("2 Jan"))
			f.Detail = fmt.Sprintf("Set for %s; the campaign starts %s.", dayList(outsideDays), start.Format("2 Jan"))
		}
		out = append(out, f)
	}
	if len(offDay) > 0 {
		out = append(out, Finding{Code: CodeDisabledDay, Severity: SeverityWarning, PostIDs: sorted(offDay),
			Message: fmt.Sprintf("%d post(s) fall on days the campaign doesn't publish (%s)", len(offDay), scheduling.DayLabels(c.PublishingDays)),
			Detail:  fmt.Sprintf("The campaign doesn't publish on %s.", weekdays(offWeekdays)),
			Fixes:   []Fix{redistribute}})
	}
	out = append(out, crowded(crowd, movableCrowd, redistribute)...)
	if s.dated {
		out = append(out, silences(s, filled, today)...)
	}
	return out
}

// silences are the gap findings of the span's days with filled days, each
// reported from today; one over before today is none. A silence running to
// the end of an open span is keyed by its first day alone, as that end
// moves on with today.
func silences(s span, filled []time.Time, today time.Time) []Finding {
	var out []Finding
	for _, g := range gaps(s.start, s.end, filled) {
		if g[1].Before(today) {
			continue
		}
		from := later(g[0], today)
		// The whole silence keys the gap, so it keeps its key as today
		// moves through it.
		scope := g[0].Format(time.DateOnly) + g[1].Format(time.DateOnly)
		if s.open && g[1].Equal(s.end) {
			scope = g[0].Format(time.DateOnly) + "open"
		}
		f := Finding{Code: CodeGap, Severity: SeverityInfo, from: from, to: g[1], since: g[0],
			scope:   scope,
			Message: gapMessage(from, g[1]),
			Detail:  fmt.Sprintf("%d days with nothing on the calendar; the longest quiet the check lets pass is %d days.", days(g[0], g[1])+1, GapDays),
			Fixes:   []Fix{{Kind: FixPlanWindow, Title: "Plan ideas for these days", From: from.Format(time.DateOnly), To: g[1].Format(time.DateOnly)}}}
		if from.After(g[0]) {
			f.Detail = quietFor(g[0], g[1])
		}
		out = append(out, f)
	}
	return out
}

// wentOut tells whether a post dated before today fills its day: it was
// published, or was set to go out and may have without its status catching
// up. One that failed, wasn't published, or never got ready didn't.
func wentOut(s models.PostStatus) bool {
	switch s {
	case models.PostStatusPublished, models.PostStatusScheduled, models.PostStatusScheduledForManualPublish:
		return true
	}
	return false
}

// gapMessage names a gap's days, from..to.
func gapMessage(from, to time.Time) string {
	if from.Equal(to) {
		return "nothing is planned on " + from.Format("2 Jan")
	}
	return fmt.Sprintf("nothing is planned from %s to %s", from.Format("2 Jan"), to.Format("2 Jan"))
}

// quietFor is the detail of a gap shown in part: the whole silence.
func quietFor(from, to time.Time) string {
	return fmt.Sprintf("The calendar is empty from %s to %s, %d days; the longest quiet the check lets pass is %d days.",
		from.Format("2 Jan"), to.Format("2 Jan"), days(from, to)+1, GapDays)
}

// crowded is a finding per platform day holding more than CrowdedPerDay
// posts, in day order; crowd and movable are keyed "platform|YYYY-MM-DD". A
// day with no movable post gets no fix: a redistribution can't thin it.
func crowded(crowd map[string][]string, movable map[string]bool, fix Fix) []Finding {
	keys := make([]string, 0, len(crowd))
	for k := range crowd {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var out []Finding
	for _, k := range keys {
		ids := crowd[k]
		if len(ids) <= CrowdedPerDay {
			continue
		}
		platform, date, _ := strings.Cut(k, "|")
		f := Finding{Code: CodeCrowdedDay, Severity: SeverityWarning, PostIDs: sorted(ids),
			Message: fmt.Sprintf("%d posts for %s on %s", len(ids), cmp.Or(platform, "no platform"), date),
			Detail:  fmt.Sprintf("A platform takes at most %d posts a day before they crowd each other out.", CrowdedPerDay),
			Fixes:   []Fix{fix}}
		if !movable[k] {
			f.Message += "; they're all scheduled, so evening out the calendar can't move them: reschedule one by hand"
			f.Fixes = []Fix{}
		}
		out = append(out, f)
	}
	return out
}

// bySeverity puts warnings before the rest, keeping their order.
func bySeverity(a, b Finding) int {
	if a.Severity == b.Severity {
		return 0
	}
	if a.Severity == SeverityWarning {
		return -1
	}
	return 1
}

// dueSoon is the finding for a post publishing within DueSoonDays of today
// that isn't written (planned) or ready (draft).
func dueSoon(p models.Post, d, today time.Time) (Finding, bool) {
	until := d.Sub(today).Hours() / 24
	if until < 0 || until > DueSoonDays {
		return Finding{}, false
	}
	switch p.Status {
	case models.PostStatusPlanned:
		return Finding{Code: CodeUnwrittenSoon, Severity: SeverityWarning, PostIDs: []string{p.ID},
			Message: fmt.Sprintf("%q publishes %s but has no body yet", p.Title, d.Format("Mon 2 Jan")),
			Detail:  "It is still a planned post, with theses and no body.",
			Fixes:   []Fix{{Kind: FixOpenPost, Title: "Write it", PostID: p.ID}}}, true
	case models.PostStatusDraft:
		return Finding{Code: CodeNotReadySoon, Severity: SeverityWarning, PostIDs: []string{p.ID},
			Message: fmt.Sprintf("%q publishes %s but isn't marked ready", p.Title, d.Format("Mon 2 Jan")),
			Detail:  "It is still a draft; it publishes once it is marked ready.",
			Fixes:   []Fix{{Kind: FixOpenPost, Title: "Finish it", PostID: p.ID}}}, true
	}
	return Finding{}, false
}

// gaps are the stretches longer than GapDays inside [start, end] with no
// post, as [first empty day, last empty day].
func gaps(start, end time.Time, days []time.Time) [][2]time.Time {
	inside := []time.Time{start.AddDate(0, 0, -1)}
	for _, d := range days {
		if !d.Before(start) && !d.After(end) {
			inside = append(inside, d)
		}
	}
	inside = append(inside, end.AddDate(0, 0, 1))
	slices.SortFunc(inside, func(a, b time.Time) int { return a.Compare(b) })
	var out [][2]time.Time
	for i := 1; i < len(inside); i++ {
		from, to := inside[i-1].AddDate(0, 0, 1), inside[i].AddDate(0, 0, -1)
		if int(to.Sub(from).Hours()/24)+1 > GapDays {
			out = append(out, [2]time.Time{from, to})
		}
	}
	return out
}

// Location is the campaign's timezone, UTC when it has none or an unknown one.
func Location(c *models.Campaign) *time.Location {
	if c.Timezone == "" {
		return time.UTC
	}
	if loc, err := time.LoadLocation(c.Timezone); err == nil {
		return loc
	}
	return time.UTC
}

// dayList is days as "Sat 2 May", "Sat 2 May and Sun 3 May", or the first
// two and how many more, in order.
func dayList(ds []time.Time) string {
	ds = slices.SortedFunc(slices.Values(ds), time.Time.Compare)
	ds = slices.CompactFunc(ds, time.Time.Equal)
	label := func(d time.Time) string { return d.Format("Mon 2 Jan") }
	switch len(ds) {
	case 0:
		return ""
	case 1:
		return label(ds[0])
	case 2:
		return label(ds[0]) + " and " + label(ds[1])
	}
	return fmt.Sprintf("%s, %s and %d more", label(ds[0]), label(ds[1]), len(ds)-2)
}

// weekdays names days of the week, Monday first, as "Sundays" or
// "Saturdays and Sundays".
func weekdays(days map[time.Weekday]bool) string {
	var names []string
	for i := range 7 {
		if d := (time.Monday + time.Weekday(i)) % 7; days[d] {
			names = append(names, d.String()+"s")
		}
	}
	return list(names)
}

func sorted(ids []string) []string {
	out := slices.Clone(ids)
	slices.Sort(out)
	return out
}

// key is a finding's stable id: its campaign, its code, its posts, and its
// scope or else its fixes' windows. Only the first fix kinds count among
// the fixes: a later kind's dates move with the calendar, and the key must
// not.
func key(campaignID, code string, ids []string, fixes []Fix, scope string) string {
	h := sha256.New()
	h.Write([]byte(campaignID + "|" + code))
	for _, id := range ids {
		h.Write([]byte("|" + id))
	}
	if scope != "" {
		h.Write([]byte("|" + scope))
	} else {
		for _, f := range fixes {
			if f.Kind == FixRedistribute || f.Kind == FixPlanWindow || f.Kind == FixOpenPost {
				h.Write([]byte("|" + f.From + f.To))
			}
		}
	}
	return code + ":" + hex.EncodeToString(h.Sum(nil))[:12]
}
