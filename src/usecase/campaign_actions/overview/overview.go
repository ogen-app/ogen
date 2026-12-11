// Package overview computes a read-only "quick overview" of a campaign:
// its brief, phases with per-phase post counts, content distribution by
// status, platform, and content type, and the calendar's problems. The same service backs
// both the Campaign Assistant's getCampaignOverview tool and the
// GET /api/campaigns/:id/overview REST endpoint.
package overview

import (
	"errors"
	"time"

	"github.com/ogen-app/ogen/src/usecase/campaign_actions/calendarcheck"
)

// ErrNotFound is returned by Service.Overview when the campaign does not exist
// (or belongs to another tenant). Handlers map it to 404.
var ErrNotFound = errors.New("campaign not found")

// Overview is the read-only snapshot returned to the assistant tool and the
// REST endpoint.
type Overview struct {
	CampaignID   string       `json:"campaignId"`
	Name         string       `json:"name"`
	Status       string       `json:"status"`
	Type         string       `json:"type"` // campaign type name
	Language     string       `json:"language"`
	Brief        Brief        `json:"brief"`
	Phases       []PhaseInfo  `json:"phases"` // ordered by sequence
	TotalPosts   int          `json:"totalPosts"`
	Distribution Distribution `json:"distribution"`
	// Goal is the CON-182 post-rate goal progress, or null when the campaign has
	// no goal configured (no positive estimated_post_count).
	Goal *GoalProgress `json:"goal"`
	// Problems are the calendar's findings, warnings first, each with the
	// fixes the campaign's assistant offers once asked to fix it by its key;
	// the campaign's dismissed ones are left out and counted.
	Problems          []calendarcheck.Finding `json:"problems"`
	ProblemsDismissed int                     `json:"problemsDismissed"`
	// DismissedProblems are the dismissed ones the calendar still has, for
	// the card to show and restore.
	DismissedProblems []calendarcheck.Finding `json:"dismissedProblems"`
	GeneratedAt       time.Time               `json:"generatedAt"`
}

// GoalProgress recaps a campaign's post-rate goal: the per-period
// target, how many committed posts land in each period, and whether the goal is
// met per period and overall. "Committed" posts are those scheduled or
// published, bucketed by their scheduled_at.
//
// A campaign with no end date has no total to reach: Periods and TotalTarget
// are null, the buckets run from its start through the current period, and
// Reached and Percent describe the current period.
type GoalProgress struct {
	Cadence        string `json:"cadence"`        // "week" | "month"
	PostsPerPeriod int    `json:"postsPerPeriod"` // = estimated_post_count
	// OpenEnded is set when the campaign has no end date.
	OpenEnded     bool         `json:"openEnded"`
	Periods       *int         `json:"periods"     extensions:"x-nullable"`
	TotalTarget   *int         `json:"totalTarget" extensions:"x-nullable"` // postsPerPeriod × periods
	TotalAchieved int          `json:"totalAchieved"`
	Reached       bool         `json:"reached"`
	Percent       int          `json:"percent"` // 0..100, capped
	Streak        int          `json:"streak"`  // trailing consecutive reached periods
	Buckets       []GoalBucket `json:"buckets"`
	// Current is the period today falls in; null before the campaign starts
	// and after it ends.
	Current *GoalPeriod `json:"current" extensions:"x-nullable"`
	// PublishedTotal counts the campaign's published posts.
	PublishedTotal int `json:"publishedTotal"`
}

// GoalPeriod is the goal period today falls in, its committed posts split
// into those already published and those still scheduled. Start is
// inclusive, End exclusive. Reached is Published + Scheduled ≥ Target, as a
// bucket counts it.
type GoalPeriod struct {
	Index     int       `json:"index"` // 1-based, as in Buckets
	Label     string    `json:"label"`
	Start     time.Time `json:"start"`
	End       time.Time `json:"end"`
	Target    int       `json:"target"`
	Published int       `json:"published"`
	Scheduled int       `json:"scheduled"`
	Reached   bool      `json:"reached"`
}

// GoalBucket is one goal period. Start is inclusive, End exclusive.
type GoalBucket struct {
	Index    int       `json:"index"` // 1-based
	Label    string    `json:"label"` // "Week 1" / "Aug 2026"
	Start    time.Time `json:"start"`
	End      time.Time `json:"end"`
	Target   int       `json:"target"`
	Achieved int       `json:"achieved"`
	Reached  bool      `json:"reached"`
}

// Brief recaps the campaign's brief fields.
type Brief struct {
	Description    string `json:"description"`
	TargetPersona  string `json:"targetPersona"`
	KeyMessages    string `json:"keyMessages"`
	ToneGuidelines string `json:"toneGuidelines"`
}

// PhaseInfo is one campaign phase plus how many posts are assigned to it — the
// content distribution across phases.
type PhaseInfo struct {
	ID        string `json:"id"`
	Sequence  int    `json:"sequence"`
	Name      string `json:"name"`
	Purpose   string `json:"purpose"`
	PostCount int    `json:"postCount"`
	// StartDate/EndDate are the phase's effective window (YYYY-MM-DD, inclusive)
	// from the campaign's phase plan; null when the campaign is undated.
	StartDate *string `json:"startDate"`
	EndDate   *string `json:"endDate"`
}

// Distribution holds the flat post breakdowns. Counts reconcile: TotalPosts
// equals the sum of each breakdown, and the sum of phase PostCounts plus
// UnassignedPhasePostCount.
type Distribution struct {
	// UnassignedPhasePostCount counts posts with no phase (or a stale phase id).
	UnassignedPhasePostCount int      `json:"unassignedPhasePostCount"`
	ByStatus                 []Bucket `json:"byStatus"`
	ByPlatform               []Bucket `json:"byPlatform"`
	ByContentType            []Bucket `json:"byContentType"`
}

// Bucket is one entry in a distribution breakdown.
type Bucket struct {
	Key   string `json:"key"`   // status string / platform id / post-type slug
	Label string `json:"label"` // human label (platform name; else the key or "None")
	Count int    `json:"count"`
}
