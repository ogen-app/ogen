package models

import (
	"time"

	"github.com/uptrace/bun"
)

// ContentPiece is a set: an original post plus the posts adapted from it for
// other platforms or accounts, all in one campaign. A post is in at most one
// set (Post.PieceID) and the original of at most one. The screen has no noun
// for it; the API calls it a piece.
type ContentPiece struct {
	bun.BaseModel `bun:"table:content_pieces,alias:pc" swaggerignore:"true"`
	TenantScoped

	ID             string `bun:"id,pk"                     json:"id"`
	CampaignID     string `bun:"campaign_id,notnull"       json:"campaign_id"`
	OriginalPostID string `bun:"original_post_id,notnull"  json:"original_post_id"`
	// IdeaID is the original's first idea when the set was made; nil when it
	// had none.
	IdeaID    *string   `bun:"idea_id"                                      json:"-"`
	CreatedAt time.Time `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt time.Time `bun:"updated_at,notnull,default:current_timestamp" json:"-"`
}

// PieceSummary is a post's set as every post read carries it. Members lists
// the whole set, whatever the read's filters, in member order.
type PieceSummary struct {
	ID             string `json:"id"`
	OriginalPostID string `json:"original_post_id"`
	// IsOriginal reports whether the post carrying the summary is the original.
	IsOriginal bool `json:"is_original"`
	// Size counts the members, the post itself included.
	Size int `json:"size"`
	// Ready counts the members that are ready, scheduled or published.
	Ready   int           `json:"ready"`
	Members []PieceMember `json:"members"`
}

// PieceMember is one post of a set, as much of it as a calendar card needs to
// draw the set without loading the posts.
type PieceMember struct {
	PostID string `json:"post_id"`
	// PlatformID is the internal platform id, as on Post.
	PlatformID      string     `json:"platform_id"`
	SocialAccountID string     `json:"social_account_id"`
	PostType        string     `json:"post_type"`
	Status          PostStatus `json:"status"`
	ScheduledAt     *time.Time `json:"scheduled_at" extensions:"x-nullable"`
	// BehindOriginal and OriginalChangedAt are the member's, as on Post.
	BehindOriginal    bool       `json:"behind_original"`
	OriginalChangedAt *time.Time `json:"original_changed_at" extensions:"x-nullable"`
}

// PostMembershipColumns are the posts columns only the set's own writes
// change. A whole-row post write leaves them out, so restating a post loaded
// before a clone made it an original never writes its set back to NULL.
var PostMembershipColumns = []string{"piece_id", "adapted_from_version_id"}

// CountsAsReady reports whether a post in this status counts toward its set's
// "3 of 5 ready": it is ready, scheduled or published. A post waiting to be
// published by hand, a failed one and one not published don't count.
func (s PostStatus) CountsAsReady() bool {
	switch s {
	case PostStatusScheduled, PostStatusReadyForPublish, PostStatusPublished:
		return true
	}
	return false
}
