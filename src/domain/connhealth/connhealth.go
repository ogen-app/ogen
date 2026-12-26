// Package connhealth decides whether a connected social account needs its
// owner's attention. The connection-health sweep notifies owners from it, and
// the platforms list shows it on each account, so the two always agree.
package connhealth

import (
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
)

// Stages an account's connection can be in; "" is healthy. expiring_soon is a
// heads-up before the token lapses; action_required means it has lapsed or
// the publisher asks for a reconnect.
const (
	StageExpiringSoon   = "expiring_soon"
	StageActionRequired = "action_required"
)

// DefaultLeadDays is the heads-up window used when none is configured.
const DefaultLeadDays = 7

// Snapshot is what is known of an account's connection health: Zernio's
// verdict and token expiry, plus the account's own publish issue.
type Snapshot struct {
	// Platform is the account's Zernio platform id.
	Platform string
	// Status is Zernio's verdict (healthy, warning, error); "" when it gave
	// none or nobody has asked yet.
	Status         string
	NeedsReconnect bool
	TokenExpiresAt *time.Time
	PublishIssue   string
}

// FromAccount is the snapshot the last health sweep saved on the account;
// empty before the first sweep.
func FromAccount(a models.SocialAccount) Snapshot {
	return Snapshot{
		Platform:       a.Platform,
		Status:         a.HealthStatus,
		NeedsReconnect: a.NeedsReconnect != nil && *a.NeedsReconnect,
		TokenExpiresAt: a.TokenExpiresAt,
		PublishIssue:   a.PublishIssue,
	}
}

// Stage is the account's stage at now, or "" while it is healthy. leadDays is
// the heads-up window before the token lapses; zero or less means
// DefaultLeadDays.
//
// A Telegram account has no token, so token health says nothing about it: it
// needs action only while its last publish found the bot no longer an admin.
// For the rest, Zernio's verdict is authoritative: for platforms whose
// short-lived access token Zernio refreshes itself (YouTube, X, …) the token
// date is always hours away while the connection is perfectly healthy, so it
// decides the stage only when Zernio sends no recognised status.
// action_required wins over expiring_soon.
func Stage(s Snapshot, now time.Time, leadDays int) string {
	if s.Platform == platforms.ZernioTelegram {
		if s.PublishIssue != "" {
			return StageActionRequired
		}
		return ""
	}
	if s.Status == "error" || s.NeedsReconnect {
		return StageActionRequired
	}
	switch s.Status {
	case "warning":
		return StageExpiringSoon
	case "healthy":
		return ""
	}
	if s.TokenExpiresAt == nil {
		return ""
	}
	if !s.TokenExpiresAt.After(now) {
		return StageActionRequired
	}
	if leadDays <= 0 {
		leadDays = DefaultLeadDays
	}
	if s.TokenExpiresAt.Sub(now) <= time.Duration(leadDays)*24*time.Hour {
		return StageExpiringSoon
	}
	return ""
}
