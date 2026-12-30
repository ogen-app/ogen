package models

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"
)

// JourneyTrigger is what enrols people in a journey.
type JourneyTrigger string

// JourneyWorkspaceCreated enrols the owner of a workspace made at signup.
const JourneyWorkspaceCreated JourneyTrigger = "workspace_created"

// JourneyStatus is where a journey is in its life. Only live and paused
// journeys enrol people and keep their scheduled steps; a paused one holds
// every step that comes due until it is live again.
type JourneyStatus string

const (
	JourneyDraft    JourneyStatus = "draft"
	JourneyLive     JourneyStatus = "live"
	JourneyPaused   JourneyStatus = "paused"
	JourneyArchived JourneyStatus = "archived"
)

// Running reports whether the journey enrols people and keeps their steps.
func (s JourneyStatus) Running() bool { return s == JourneyLive || s == JourneyPaused }

// The skip rules a journey step can carry. Each is checked against the
// person's workspace when the step comes due.
const (
	RuleHasConnectedAccount = "has_connected_account"
	RuleHasCampaign         = "has_campaign"
	RuleHasPublishedPost    = "has_published_post"
	// RuleBillingStatusIn matches when the workspace's billing status is one
	// of the rule's params.
	RuleBillingStatusIn = "billing_status_in"
)

// JourneyRules lists the skip rules, in menu order.
var JourneyRules = []string{RuleHasConnectedAccount, RuleHasCampaign, RuleHasPublishedPost, RuleBillingStatusIn}

// EmailJourney is an automated email sequence: a trigger, versioned steps and
// a status. Versions holds every saved version; CurrentVersion is the one a
// scheduled step is resolved against when it comes due.
type EmailJourney struct {
	bun.BaseModel `bun:"table:email_journeys,alias:ej" swaggerignore:"true"`

	ID             string           `bun:"id,pk"                                        json:"id"`
	Key            string           `bun:"key,notnull"                                  json:"key"`
	Name           string           `bun:"name,notnull"                                 json:"name"`
	Description    string           `bun:"description,notnull"                          json:"description"`
	Trigger        JourneyTrigger   `bun:"trigger,notnull"                              json:"trigger"`
	Status         JourneyStatus    `bun:"status,notnull"                               json:"status"`
	CurrentVersion int              `bun:"current_version,notnull"                      json:"current_version"`
	Versions       []JourneyVersion `bun:"versions,type:jsonb,notnull"                  json:"versions"`
	CreatedBy      string           `bun:"created_by,notnull"                           json:"created_by"`
	CreatedAt      time.Time        `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt      time.Time        `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// JourneyVersion is one saved set of steps.
type JourneyVersion struct {
	Version   int           `json:"version"`
	CreatedAt time.Time     `json:"created_at"`
	CreatedBy string        `json:"created_by"`
	Steps     []JourneyStep `json:"steps"`
}

// JourneyStep is one email of a journey. UID stays the same across versions,
// so a scheduled step finds itself in a newer version. A step with a topic is
// marketing mail; one without is transactional.
type JourneyStep struct {
	UID         string         `json:"uid"`
	TemplateKey string         `json:"template_key"`
	Wait        JourneyWait    `json:"wait"`
	Window      *JourneyWindow `json:"window,omitempty"`
	Skip        []JourneyRule  `json:"skip"`
	Topic       string         `json:"topic"`
}

// JourneyWait is how long a step waits after the step before it.
type JourneyWait struct {
	Days  int `json:"days"`
	Hours int `json:"hours"`
}

// Duration is the wait as a duration.
func (w JourneyWait) Duration() time.Duration {
	return time.Duration(w.Days)*24*time.Hour + time.Duration(w.Hours)*time.Hour
}

// JourneyWindow limits when a step is sent: From and To are "HH:MM" in UTC.
// When From is after To the window spans midnight; equal bounds are no limit.
type JourneyWindow struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// JourneyRule is one skip rule and its params.
type JourneyRule struct {
	Rule   string   `json:"rule"`
	Params []string `json:"params,omitempty"`
}

// Kind is the email kind the step is sent as.
func (s *JourneyStep) Kind() EmailKind {
	if s.Topic != "" {
		return EmailKindMarketing
	}
	return EmailKindTransactional
}

// Current returns the current version, or nil before the first save.
func (j *EmailJourney) Current() *JourneyVersion {
	return j.Version(j.CurrentVersion)
}

// Version returns version n, or nil when there is none.
func (j *EmailJourney) Version(n int) *JourneyVersion {
	i := slices.IndexFunc(j.Versions, func(v JourneyVersion) bool { return v.Version == n })
	if i < 0 {
		return nil
	}
	return &j.Versions[i]
}

// StepIndex is the position of the step with uid, or -1.
func (v *JourneyVersion) StepIndex(uid string) int {
	return slices.IndexFunc(v.Steps, func(s JourneyStep) bool { return s.UID == uid })
}

// NextStep returns the step to schedule after the step with uid has run,
// resolved against the current version, or nil when the journey ends there.
// A step still in the current version is followed by the one after it. A
// step since removed is followed by whatever now holds its position, in the
// newest version that had it, so removing a step moves people on to the next
// one and replacing it moves them to the replacement.
func (j *EmailJourney) NextStep(uid string) *JourneyStep {
	cur := j.Current()
	if cur == nil {
		return nil
	}
	next := cur.StepIndex(uid) + 1
	if next == 0 {
		next = j.removedPosition(uid)
	}
	if next < 0 || next >= len(cur.Steps) {
		return nil
	}
	return &cur.Steps[next]
}

// removedPosition is the position the step with uid had in the newest
// version that has it, or -1.
func (j *EmailJourney) removedPosition(uid string) int {
	best, at := 0, -1
	for i := range j.Versions {
		v := &j.Versions[i]
		if idx := v.StepIndex(uid); idx >= 0 && v.Version > best {
			best, at = v.Version, idx
		}
	}
	return at
}

// ParseClock parses "HH:MM" into minutes after midnight.
func ParseClock(s string) (int, bool) {
	h, m, ok := strings.Cut(s, ":")
	if !ok || len(h) != 2 || len(m) != 2 {
		return 0, false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, false
	}
	return hh*60 + mm, true
}

// Next returns t when it falls inside the window, or the moment the window
// next opens. A nil or unparsable window is no limit.
func (w *JourneyWindow) Next(t time.Time) time.Time {
	if w == nil {
		return t
	}
	from, ok1 := ParseClock(w.From)
	to, ok2 := ParseClock(w.To)
	if !ok1 || !ok2 || from == to {
		return t
	}
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	now := int(t.Sub(day) / time.Minute)
	inside := now >= from && now < to
	if from > to {
		inside = now >= from || now < to
	}
	if inside {
		return t
	}
	open := day.Add(time.Duration(from) * time.Minute)
	if now >= from {
		open = open.AddDate(0, 0, 1)
	}
	return open
}

// JourneyIdempotencyKey keys one person's step of a journey: the send's
// idempotency key and its outbox dedupe key, so nobody gets a step twice.
func JourneyIdempotencyKey(journeyID, stepUID, userID string) string {
	return "journey:" + journeyID + ":" + stepUID + ":" + userID
}

// JourneyStepJob is one person's step to schedule.
type JourneyStepJob struct {
	JourneyID string
	Step      JourneyStep
	UserID    string
	TenantID  string
	At        time.Time
}

// JourneyStepRef names one person's scheduled step of a journey.
type JourneyStepRef struct {
	JourneyID string
	StepUID   string
	UserID    string
	TenantID  string
}

// JourneyAction is what a step does when it comes due.
type JourneyAction int

const (
	// JourneySend sends the step.
	JourneySend JourneyAction = iota
	// JourneySettle sends nothing; Status is logged when set, and the next
	// step is scheduled when Advance is set.
	JourneySettle
	// JourneyDefer asks for the step to be tried again After from now.
	JourneyDefer
)

// JourneyDue is the decision for a step that came due.
type JourneyDue struct {
	Action  JourneyAction
	Step    *JourneyStep
	Status  EmailLogStatus
	Advance bool
	After   time.Duration
	Reason  string
}
