package models

import (
	"strconv"
	"time"

	"github.com/uptrace/bun"
)

// FeedbackType is what a user is sending.
type FeedbackType string

const (
	FeedbackTypeBug      FeedbackType = "bug"
	FeedbackTypeIdea     FeedbackType = "idea"
	FeedbackTypeQuestion FeedbackType = "question"
	FeedbackTypePraise   FeedbackType = "praise"
)

// Valid reports whether t is a known type.
func (t FeedbackType) Valid() bool {
	switch t {
	case FeedbackTypeBug, FeedbackTypeIdea, FeedbackTypeQuestion, FeedbackTypePraise:
		return true
	default:
		return false
	}
}

// FeedbackSource is where feedback was sent from: the form, a one-tap prompt,
// or a thumbs-down on an Assistant answer.
type FeedbackSource string

const (
	FeedbackSourceForm      FeedbackSource = "form"
	FeedbackSourcePrompt    FeedbackSource = "prompt"
	FeedbackSourceAssistant FeedbackSource = "assistant"
)

// Valid reports whether s is a known source.
func (s FeedbackSource) Valid() bool {
	switch s {
	case FeedbackSourceForm, FeedbackSourcePrompt, FeedbackSourceAssistant:
		return true
	default:
		return false
	}
}

// FeedbackStatus is where an item is in the Ogen team's triage. Items are
// created new; only the admin service moves them.
type FeedbackStatus string

const (
	FeedbackStatusNew           FeedbackStatus = "new"
	FeedbackStatusInReview      FeedbackStatus = "in_review"
	FeedbackStatusBacklog       FeedbackStatus = "backlog"
	FeedbackStatusInDevelopment FeedbackStatus = "in_development"
	FeedbackStatusDone          FeedbackStatus = "done"
	FeedbackStatusRejected      FeedbackStatus = "rejected"
	FeedbackStatusDuplicate     FeedbackStatus = "duplicate"
)

// Valid reports whether s is a known status.
func (s FeedbackStatus) Valid() bool {
	switch s {
	case FeedbackStatusNew, FeedbackStatusInReview, FeedbackStatusBacklog, FeedbackStatusInDevelopment,
		FeedbackStatusDone, FeedbackStatusRejected, FeedbackStatusDuplicate:
		return true
	default:
		return false
	}
}

// Open reports whether the item is still being worked on.
func (s FeedbackStatus) Open() bool {
	switch s {
	case FeedbackStatusNew, FeedbackStatusInReview, FeedbackStatusBacklog, FeedbackStatusInDevelopment:
		return true
	default:
		return false
	}
}

// OpenFeedbackStatuses are the statuses FeedbackStatus.Open accepts.
var OpenFeedbackStatuses = []FeedbackStatus{
	FeedbackStatusNew, FeedbackStatusInReview, FeedbackStatusBacklog, FeedbackStatusInDevelopment,
}

// FeedbackAttachmentKind is how the ui shows an attached file.
type FeedbackAttachmentKind string

const (
	FeedbackAttachmentImage FeedbackAttachmentKind = "image"
	FeedbackAttachmentVideo FeedbackAttachmentKind = "video"
	FeedbackAttachmentFile  FeedbackAttachmentKind = "file"
)

// FeedbackEventStatus is the kind of a status change, the only event kind a
// tester sees.
const FeedbackEventStatus = "status"

// Feedback is one item a user sent. It belongs to the account that sent it,
// in that workspace: UserID is nil once the user is removed from the
// workspace, and AuthorName / AuthorEmail keep who it was.
type Feedback struct {
	bun.BaseModel `bun:"table:feedback,alias:fb" swaggerignore:"true"`
	TenantScoped

	ID                 string         `bun:"id,pk"`
	Number             int64          `bun:"number,nullzero,autoincrement"`
	AccountID          string         `bun:"account_id,notnull"`
	UserID             *string        `bun:"user_id"`
	AuthorName         string         `bun:"author_name,notnull"`
	AuthorEmail        string         `bun:"author_email,notnull"`
	Type               FeedbackType   `bun:"type,notnull"`
	Source             FeedbackSource `bun:"source,notnull"`
	Message            string         `bun:"message,notnull"`
	Details            JSONMap        `bun:"details,type:jsonb,notnull"`
	Rating             *int           `bun:"rating"`
	Context            JSONMap        `bun:"context,type:jsonb,notnull"`
	PromptKey          *string        `bun:"prompt_key"`
	AssistantMessageID *string        `bun:"assistant_message_id"`
	Status             FeedbackStatus `bun:"status,notnull"`
	MergedIntoID       *string        `bun:"merged_into_id"`
	ActivityAt         time.Time      `bun:"activity_at,notnull,default:current_timestamp"`
	TesterSeenAt       *time.Time     `bun:"tester_seen_at"`
	CreatedAt          time.Time      `bun:"created_at,notnull,default:current_timestamp"`
	UpdatedAt          time.Time      `bun:"updated_at,notnull,default:current_timestamp"`

	// The admin side, written from Harbor.
	AssigneeEmail       *string    `bun:"assignee_email"`
	ClosedAt            *time.Time `bun:"closed_at"`
	FirstReplyAt        *time.Time `bun:"first_reply_at"`
	StatusChangedByKind string     `bun:"status_changed_by_kind,notnull"`
	StatusChangedAt     *time.Time `bun:"status_changed_at"`
	ReplyEmailSentAt    *time.Time `bun:"reply_email_sent_at"`
}

// DisplayID is the item's number as everyone sees it: FB-<number>.
func (f *Feedback) DisplayID() string { return FeedbackDisplayID(f.Number) }

// FeedbackDisplayID formats a feedback number as FB-<number>.
func FeedbackDisplayID(number int64) string { return "FB-" + strconv.FormatInt(number, 10) }

// FeedbackAttachment is a file attached to feedback. FeedbackID is nil from
// finalize until the feedback is sent; PurgedAt is set once retention deleted
// the object.
type FeedbackAttachment struct {
	bun.BaseModel `bun:"table:feedback_attachments,alias:fba" swaggerignore:"true"`
	TenantScoped

	ID         string                 `bun:"id,pk"`
	FeedbackID *string                `bun:"feedback_id"`
	AccountID  string                 `bun:"account_id,notnull"`
	Kind       FeedbackAttachmentKind `bun:"kind,notnull"`
	Name       string                 `bun:"name,notnull"`
	MimeType   string                 `bun:"mime_type,notnull"`
	SizeBytes  int64                  `bun:"size_bytes,notnull"`
	S3Key      string                 `bun:"s3_key,notnull"`
	CreatedAt  time.Time              `bun:"created_at,notnull,default:current_timestamp"`
	PurgedAt   *time.Time             `bun:"purged_at"`
}

// FeedbackMessage is a reply from the Ogen team, or an internal note the
// tester never sees.
type FeedbackMessage struct {
	bun.BaseModel `bun:"table:feedback_messages,alias:fbm" swaggerignore:"true"`
	TenantScoped

	ID         string `bun:"id,pk"`
	FeedbackID string `bun:"feedback_id,notnull"`
	Body       string `bun:"body,notnull"`
	Internal   bool   `bun:"internal,notnull"`
	// Silent marks a reply posted without telling the tester.
	Silent      bool       `bun:"silent,notnull"`
	Author      string     `bun:"author,notnull"`
	AuthorName  string     `bun:"author_name,notnull"`
	AuthorLabel string     `bun:"author_label,notnull"`
	CreatedAt   time.Time  `bun:"created_at,notnull,default:current_timestamp"`
	EditedAt    *time.Time `bun:"edited_at"`
}

// FeedbackEvent is one change in an item's history. Kind FeedbackEventStatus
// carries FromStatus and ToStatus. Actor is the actor's email, ActorKind
// admin, linear or system.
type FeedbackEvent struct {
	bun.BaseModel `bun:"table:feedback_events,alias:fbe" swaggerignore:"true"`
	TenantScoped

	ID         string         `bun:"id,pk"`
	FeedbackID string         `bun:"feedback_id,notnull"`
	Kind       string         `bun:"kind,notnull"`
	FromStatus FeedbackStatus `bun:"from_status,notnull"`
	ToStatus   FeedbackStatus `bun:"to_status,notnull"`
	Reason     string         `bun:"reason,notnull"`
	Actor      string         `bun:"actor,notnull"`
	ActorKind  string         `bun:"actor_kind,notnull"`
	ActorName  string         `bun:"actor_name,notnull"`
	Payload    JSONMap        `bun:"payload,type:jsonb,notnull"`
	CreatedAt  time.Time      `bun:"created_at,notnull,default:current_timestamp"`
}

// FeedbackPromptState is when one user was shown, dismissed or answered one
// prompt.
type FeedbackPromptState struct {
	bun.BaseModel `bun:"table:feedback_prompt_states,alias:fbp" swaggerignore:"true"`
	TenantScoped

	UserID      string     `bun:"user_id,pk"`
	Key         string     `bun:"key,pk"`
	ShownAt     *time.Time `bun:"shown_at"`
	DismissedAt *time.Time `bun:"dismissed_at"`
	AnsweredAt  *time.Time `bun:"answered_at"`
}

// FeedbackSettings is the platform's single feedback settings row. Prompts
// maps a prompt key to whether it is on.
type FeedbackSettings struct {
	bun.BaseModel `bun:"table:feedback_settings,alias:fbs" swaggerignore:"true"`

	ID                      bool            `bun:"id,pk"`
	Prompts                 map[string]bool `bun:"prompts,type:jsonb,notnull"`
	AssistantThumbs         bool            `bun:"assistant_thumbs,notnull"`
	AttachmentRetentionDays int             `bun:"attachment_retention_days,notnull"`
	// SignAs labels a reply for the tester; {first_name} is the admin's.
	SignAs    string    `bun:"sign_as,notnull"`
	UpdatedAt time.Time `bun:"updated_at,notnull,default:current_timestamp"`
}

// FeedbackTag is one tag on an item.
type FeedbackTag struct {
	bun.BaseModel `bun:"table:feedback_tags,alias:fbt" swaggerignore:"true"`
	TenantScoped

	FeedbackID string `bun:"feedback_id,pk"`
	Tag        string `bun:"tag,pk"`
}

// FeedbackIssueLink is a Linear issue an item is linked to, as Harbor last saw
// it.
type FeedbackIssueLink struct {
	bun.BaseModel `bun:"table:feedback_issue_links,alias:fbl" swaggerignore:"true"`
	TenantScoped

	FeedbackID string    `bun:"feedback_id,pk"`
	Provider   string    `bun:"provider,notnull"`
	IssueID    string    `bun:"issue_id,pk"`
	Key        string    `bun:"key,notnull"`
	URL        string    `bun:"url,notnull"`
	Title      string    `bun:"title,notnull"`
	StateType  string    `bun:"state_type,notnull"`
	StateName  string    `bun:"state_name,notnull"`
	SyncedAt   time.Time `bun:"synced_at,notnull,default:current_timestamp"`
}

// DefaultFeedbackSettings are the settings the migration seeds, used when the
// row can't be read.
func DefaultFeedbackSettings() FeedbackSettings {
	return FeedbackSettings{
		ID:                      true,
		Prompts:                 map[string]bool{"first_post": true, "first_campaign": true, "day_14": false},
		AssistantThumbs:         true,
		AttachmentRetentionDays: 180,
		SignAs:                  DefaultFeedbackSignAs,
	}
}

// DefaultFeedbackSignAs labels a reply when the settings name no other way.
const DefaultFeedbackSignAs = "{first_name} · Ogen team"
