package feedback

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// Context limits.
const (
	MaxContextBytes    = 32 * 1024
	maxConsoleErrors   = 20
	maxConsoleErrRunes = 500
	recentActionsLimit = 10
	recentActionsSince = 30 * time.Minute
)

// ClientContext is what the ui captured and showed the user before sending.
// The Include switches are the user's choices: an excluded part is dropped.
type ClientContext struct {
	Route                string   `json:"route,omitempty"`
	Screen               string   `json:"screen,omitempty"`
	CampaignID           string   `json:"campaign_id,omitempty"`
	PostID               string   `json:"post_id,omitempty"`
	UIVersion            string   `json:"ui_version,omitempty"`
	Viewport             string   `json:"viewport,omitempty"`
	Locale               string   `json:"locale,omitempty"`
	TZ                   string   `json:"tz,omitempty"`
	ConsoleErrors        []string `json:"console_errors,omitempty"`
	SentryTraceID        string   `json:"sentry_trace_id,omitempty"`
	SentryReplayID       string   `json:"sentry_replay_id,omitempty"`
	IncludePost          bool     `json:"include_post"`
	IncludeErrors        bool     `json:"include_errors"`
	IncludeRecentActions bool     `json:"include_recent_actions"`
	IncludeReplay        bool     `json:"include_replay"`
}

// storedContext is the context saved with an item: the client's fields and
// the ones the server stamps, which the client can't set.
type storedContext struct {
	ClientContext
	APIVersion string    `json:"api_version"`
	UserAgent  string    `json:"user_agent,omitempty"`
	TenantID   string    `json:"tenant_id"`
	UserID     string    `json:"user_id"`
	ReceivedAt time.Time `json:"received_at"`
	// RecentActions are the sender's latest activity events, when they chose
	// to include them.
	RecentActions []recentAction `json:"recent_actions,omitempty"`
}

// recentAction is one of the sender's activity events.
type recentAction struct {
	Category   string    `json:"category"`
	Type       string    `json:"type"`
	EntityType string    `json:"entity_type,omitempty"`
	EntityID   string    `json:"entity_id,omitempty"`
	At         time.Time `json:"at"`
}

// buildContext drops what the user excluded and ids that aren't the caller's
// workspace's, stamps the server fields, and refuses a context over
// MaxContextBytes.
func (s *Service) buildContext(ctx context.Context, c Caller, cc ClientContext) (models.JSONMap, error) {
	if !cc.IncludePost {
		cc.PostID = ""
	}
	if !cc.IncludeErrors {
		cc.ConsoleErrors = nil
	}
	if !cc.IncludeReplay {
		cc.SentryReplayID = ""
	}
	cc.ConsoleErrors = trimConsoleErrors(cc.ConsoleErrors)
	campaignOK, postOK, err := s.repo.TenantRefs(ctx, cc.CampaignID, cc.PostID)
	if err != nil {
		return nil, err
	}
	if !campaignOK {
		cc.CampaignID = ""
	}
	if !postOK {
		cc.PostID = ""
	}
	now := s.now().UTC()
	sc := storedContext{
		ClientContext: cc,
		APIVersion:    s.apiVersion,
		UserAgent:     c.UserAgent,
		TenantID:      c.TenantID,
		UserID:        c.UserID,
		ReceivedAt:    now,
	}
	if cc.IncludeRecentActions {
		sc.RecentActions = s.recentActions(ctx, c.UserID, now)
	}
	raw, err := json.Marshal(sc)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxContextBytes {
		return nil, ErrContextTooLarge
	}
	var out models.JSONMap
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// recentActions reads the user's last recentActionsLimit events of the past
// recentActionsSince. Activity is best-effort context: a failed read is
// logged and the feedback is sent without it.
func (s *Service) recentActions(ctx context.Context, userID string, now time.Time) []recentAction {
	if s.recent == nil {
		return nil
	}
	events, err := s.recent.RecentForUser(ctx, userID, now.Add(-recentActionsSince), recentActionsLimit)
	if err != nil {
		slog.WarnContext(ctx, "feedback: recent activity not read", logging.AttrComponent, "feedback", logging.AttrError, err)
		return nil
	}
	out := make([]recentAction, 0, len(events))
	for _, e := range events {
		out = append(out, recentAction{
			Category: e.Category, Type: e.Type, EntityType: e.EntityType, EntityID: e.EntityID, At: e.OccurredAt.UTC(),
		})
	}
	return out
}

// trimConsoleErrors keeps the last maxConsoleErrors errors, each cut to
// maxConsoleErrRunes.
func trimConsoleErrors(errs []string) []string {
	if len(errs) > maxConsoleErrors {
		errs = errs[len(errs)-maxConsoleErrors:]
	}
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		if utf8.RuneCountInString(e) > maxConsoleErrRunes {
			e = string([]rune(e)[:maxConsoleErrRunes])
		}
		out = append(out, e)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
