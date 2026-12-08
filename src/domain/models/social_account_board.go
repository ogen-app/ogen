package models

import (
	"time"

	"github.com/uptrace/bun"
)

// SocialAccountBoard is Ogen's copy of one board on a connected Pinterest
// account. The list is refreshed from Zernio on read when it is stale; a board
// missing from the latest list no longer exists on Pinterest. IsDefault and
// LastUsedAt are Ogen's own: Zernio can set an account's default board but
// never reports it, and recent use is what this workspace published.
type SocialAccountBoard struct {
	bun.BaseModel `bun:"table:social_account_boards,alias:sab" swaggerignore:"true"`
	TenantScoped

	SocialAccountID string     `bun:"social_account_id,pk"     json:"-"`
	BoardID         string     `bun:"board_id,pk"              json:"id"`
	Name            string     `bun:"name,notnull"             json:"name"`
	Description     string     `bun:"description,notnull"      json:"description"`
	Privacy         string     `bun:"privacy,notnull"          json:"privacy"`
	URL             string     `bun:"url,notnull"              json:"url"`
	IsDefault       bool       `bun:"is_default,notnull"       json:"isDefault"`
	LastUsedAt      *time.Time `bun:"last_used_at,nullzero"    json:"lastUsedAt"`
	RefreshedAt     time.Time  `bun:"refreshed_at,notnull"     json:"-"`
}

// SocialAccountSettings holds an account's own options in
// social_accounts.settings. A nil field means the default.
type SocialAccountSettings struct {
	// TagLinks adds UTM parameters to the destination links sent with this
	// account's posts. On by default.
	TagLinks *bool `json:"tag_links,omitempty"`
}

// TagsLinks reports whether destination links get UTM parameters.
func (s SocialAccountSettings) TagsLinks() bool {
	return s.TagLinks == nil || *s.TagLinks
}
