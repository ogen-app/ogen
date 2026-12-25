package models

import (
	"time"

	"github.com/uptrace/bun"
)

// SocialAccount is the local view of a Zernio-connected account.
// The primary key matches Zernio's accountId so reconciler
// upserts can key off it directly.
//
// Soft-delete is the default disconnect path: DeletedAt set to a
// non-nil time means the account was removed on Zernio's side, and
// the row is preserved so future Pieces / Posts that reference it
// keep their FK integrity.
type SocialAccount struct {
	bun.BaseModel `bun:"table:social_accounts,alias:sa" swaggerignore:"true"`
	TenantScoped  // tenant_id column + central scoping hooks

	ID           string     `bun:"id,pk"                 json:"id"`
	Platform     string     `bun:"platform,notnull"      json:"platform"`
	ProfileID    string     `bun:"profile_id,notnull"    json:"profile_id"`
	Username     string     `bun:"username,notnull"      json:"username"`
	DisplayName  string     `bun:"display_name,notnull"  json:"display_name"`
	IsActive     bool       `bun:"is_active,notnull"     json:"is_active"`
	RawJSON      string     `bun:"raw_json,notnull"      json:"-"`
	ConnectedAt  time.Time  `bun:"connected_at,notnull"  json:"connected_at"`
	LastSyncedAt time.Time  `bun:"last_synced_at,notnull" json:"last_synced_at"`
	DeletedAt    *time.Time `bun:"deleted_at,nullzero"   json:"deleted_at,omitempty"`

	// Settings are the account's own options. They are kept out of the
	// reconciler's upsert set so a sync never resets them.
	Settings SocialAccountSettings `bun:"settings,type:jsonb,notnull" json:"settings"`

	// Picture. SourceAvatarURL is the link Zernio reports; it points at the
	// platform's CDN and expires (Zernio keeps the link it got at connect), so
	// it is never sent to a client. AvatarKey is our stored copy, made from the
	// link in AvatarKeySource and empty until a copy succeeds;
	// AvatarCopyFailures counts the failed attempts at the current link. The
	// copy columns are kept out of the reconciler's upsert set so a sync never
	// overwrites them. AvatarURL is a link to the copy, minted per read by the
	// handler that returns the account, and empty when there is no copy.
	SourceAvatarURL    string `bun:"avatar_url,notnull"           json:"-"`
	AvatarKey          string `bun:"avatar_key,notnull"           json:"-"`
	AvatarKeySource    string `bun:"avatar_key_source,notnull"    json:"-"`
	AvatarCopyFailures int    `bun:"avatar_copy_failures,notnull" json:"-"`
	AvatarURL          string `bun:"-"                            json:"avatar_url"`

	// Health snapshot. Populated by the detect_expiring_connections
	// sweep from Zernio's GET /v1/accounts/health; all nullable and NULL until
	// the first sweep. TokenExpiresAt is the forward-looking token expiry that
	// drives the "connection expiring" owner notification; HealthStatus is
	// Zernio's healthy/warning/error verdict. Kept out of the reconciler's
	// upsert set so a sync never overwrites them. UnhealthySince marks the start
	// of the current unhealthy episode (NULL while healthy) and anchors the
	// notify-once dedupe.
	TokenExpiresAt      *time.Time `bun:"token_expires_at,nullzero"       json:"token_expires_at,omitempty"`
	TokenValid          *bool      `bun:"token_valid,nullzero"            json:"token_valid,omitempty"`
	HealthStatus        string     `bun:"health_status,nullzero"          json:"health_status,omitempty"`
	NeedsReconnect      *bool      `bun:"needs_reconnect,nullzero"        json:"needs_reconnect,omitempty"`
	LastHealthCheckedAt *time.Time `bun:"last_health_checked_at,nullzero" json:"last_health_checked_at,omitempty"`
	UnhealthySince      *time.Time `bun:"unhealthy_since,nullzero"        json:"unhealthy_since,omitempty"`

	// Telegram chat the account posts to: ChatType is channel, group or
	// supergroup and ChatID Telegram's id. Set at connect and kept out of the
	// reconciler's upsert set; empty for every other network.
	ChatType string `bun:"chat_type,nullzero" json:"chat_type,omitempty"`
	ChatID   string `bun:"chat_id,nullzero"   json:"-"`
	// PublishIssue names why publishing through the account stopped working
	// (PublishIssueBotNotAdmin), from the last failed publish. The next
	// successful publish or a re-connect clears it; the health sweep leaves it.
	PublishIssue   string     `bun:"publish_issue,nullzero"    json:"publish_issue,omitempty"`
	PublishIssueAt *time.Time `bun:"publish_issue_at,nullzero" json:"publish_issue_at,omitempty"`

	// ConnectedViaInviteID is the connect link the account was connected
	// through, empty when someone in the workspace connected it. Kept out of
	// the reconciler's upsert set.
	ConnectedViaInviteID string `bun:"connected_via_invite_id,nullzero" json:"-"`
}

// Telegram chat types, as Zernio reports them.
const (
	ChatTypeChannel    = "channel"
	ChatTypeGroup      = "group"
	ChatTypeSupergroup = "supergroup"
)

// PublishIssueBotNotAdmin: Zernio's Telegram bot is no longer an admin of the
// chat (removed, or its rights taken away), so posts to it fail.
const PublishIssueBotNotAdmin = "telegram_bot_not_admin"
