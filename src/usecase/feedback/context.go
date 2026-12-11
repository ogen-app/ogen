package feedback

import (
	"context"
	"encoding/json"
	"time"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Context limits.
const (
	MaxContextBytes    = 32 * 1024
	maxConsoleErrors   = 20
	maxConsoleErrRunes = 500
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
	sc := storedContext{
		ClientContext: cc,
		APIVersion:    s.apiVersion,
		UserAgent:     c.UserAgent,
		TenantID:      c.TenantID,
		UserID:        c.UserID,
		ReceivedAt:    s.now().UTC(),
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
