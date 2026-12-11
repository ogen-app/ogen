package models

import (
	"time"

	"github.com/uptrace/bun"
)

// AssistantRatingValue is a thumbs up or down.
type AssistantRatingValue string

const (
	AssistantRatingUp   AssistantRatingValue = "up"
	AssistantRatingDown AssistantRatingValue = "down"
)

// Valid reports whether v is up or down.
func (v AssistantRatingValue) Valid() bool {
	return v == AssistantRatingUp || v == AssistantRatingDown
}

// AssistantMessageRating is one user's thumbs on an Assistant answer. A down
// vote with reasons or a comment created feedback, linked by FeedbackID; the
// link stays when the vote changes.
type AssistantMessageRating struct {
	bun.BaseModel `bun:"table:assistant_message_ratings,alias:amr" swaggerignore:"true"`
	TenantScoped

	MessageID  string               `bun:"message_id,pk"`
	UserID     string               `bun:"user_id,pk"`
	Value      AssistantRatingValue `bun:"value,notnull"`
	Reasons    StringSlice          `bun:"reasons,type:jsonb,notnull"`
	Comment    string               `bun:"comment,notnull"`
	FeedbackID *string              `bun:"feedback_id"`
	CreatedAt  time.Time            `bun:"created_at,notnull,default:current_timestamp"`
	UpdatedAt  time.Time            `bun:"updated_at,notnull,default:current_timestamp"`
}
