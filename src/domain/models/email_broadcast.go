package models

import (
	"encoding/json"
	"time"

	"github.com/uptrace/bun"
)

// BroadcastStatus is where a broadcast is in its life: a draft is edited,
// a scheduled one waits for its time, a sending one is paging through its
// audience, and a sent or stopped one is done.
type BroadcastStatus string

const (
	BroadcastDraft     BroadcastStatus = "draft"
	BroadcastScheduled BroadcastStatus = "scheduled"
	BroadcastSending   BroadcastStatus = "sending"
	BroadcastSent      BroadcastStatus = "sent"
	BroadcastStopped   BroadcastStatus = "stopped"
)

// BroadcastContentVersion is the schema version of the documents the
// renderer reads.
const BroadcastContentVersion = 1

// EmailBroadcast is a one-off marketing send to an audience as a topic.
// Content is the BlockNote document Harbor's editor saves. OutboxID is the
// first dispatch page's outbox row, and names the run: a dispatch page whose
// run isn't the broadcast's does nothing. PageCursor and PageContacts are the
// latest dispatch page (nil before the first): the cursor it started after
// and the contacts it queued.
type EmailBroadcast struct {
	bun.BaseModel `bun:"table:email_broadcasts,alias:eb" swaggerignore:"true"`

	ID             string          `bun:"id,pk"                                        json:"id"`
	Name           string          `bun:"name,notnull"                                 json:"name"`
	Label          string          `bun:"label,notnull"                                json:"label"`
	Subject        string          `bun:"subject,notnull"                              json:"subject"`
	PreviewText    string          `bun:"preview_text,notnull"                         json:"preview_text"`
	FromName       string          `bun:"from_name,notnull"                            json:"from_name"`
	ReplyTo        string          `bun:"reply_to,notnull"                             json:"reply_to"`
	Topic          string          `bun:"topic,nullzero"                               json:"topic,omitempty"`
	AudienceID     string          `bun:"audience_id,nullzero"                         json:"audience_id,omitempty"`
	Content        json.RawMessage `bun:"content,type:jsonb,notnull"                   json:"content"`
	ContentVersion int             `bun:"content_version,notnull"                      json:"content_version"`
	ReleaseNumber  int             `bun:"release_number,nullzero"                      json:"release_number,omitzero"`
	Status         BroadcastStatus `bun:"status,notnull"                               json:"status"`
	ScheduledAt    *time.Time      `bun:"scheduled_at"                                 json:"scheduled_at,omitempty"`
	StartedAt      *time.Time      `bun:"started_at"                                   json:"started_at,omitempty"`
	FinishedAt     *time.Time      `bun:"finished_at"                                  json:"finished_at,omitempty"`
	OutboxID       string          `bun:"outbox_id,nullzero"                           json:"-"`
	Dispatched     int             `bun:"dispatched,notnull"                           json:"dispatched"`
	PageCursor     *string         `bun:"page_cursor"                                  json:"-"`
	PageContacts   []string        `bun:"page_contacts,type:jsonb"                     json:"-"`
	ReachAtSend    *BroadcastReach `bun:"reach_at_send,type:jsonb"                     json:"reach_at_send,omitempty"`
	TestSends      int             `bun:"test_sends,notnull"                           json:"-"`
	CreatedBy      string          `bun:"created_by,notnull"                           json:"created_by"`
	UpdatedBy      string          `bun:"updated_by,notnull"                           json:"updated_by"`
	CreatedAt      time.Time       `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt      time.Time       `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// BroadcastReach is who an audience reaches as a topic. Each contact counts
// once, under the first reason that keeps them out: suppressed, then
// unconfirmed, then the topic off.
type BroadcastReach struct {
	Total       int `bun:"total"       json:"total"`
	Reachable   int `bun:"reachable"   json:"reachable"`
	Suppressed  int `bun:"suppressed"  json:"suppressed"`
	Unconfirmed int `bun:"unconfirmed" json:"unconfirmed"`
	TopicOff    int `bun:"topic_off"   json:"topic_off"`
}

// Editable reports whether the broadcast can still be changed or deleted.
func (b *EmailBroadcast) Editable() bool { return b.Status == BroadcastDraft }

// EmailSavedBlock is a group of blocks the team reuses. Blocks is a JSON
// array of BlockNote blocks; inserting it copies them.
type EmailSavedBlock struct {
	bun.BaseModel `bun:"table:email_saved_blocks,alias:esb" swaggerignore:"true"`

	ID          string          `bun:"id,pk"                                        json:"id"`
	Name        string          `bun:"name,notnull"                                 json:"name"`
	Description string          `bun:"description,notnull"                          json:"description"`
	Blocks      json.RawMessage `bun:"blocks,type:jsonb,notnull"                    json:"blocks"`
	CreatedBy   string          `bun:"created_by,notnull"                           json:"created_by"`
	UpdatedBy   string          `bun:"updated_by,notnull"                           json:"updated_by"`
	CreatedAt   time.Time       `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt   time.Time       `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// EmailImage is one file on the public, permanent email image host.
type EmailImage struct {
	bun.BaseModel `bun:"table:email_images,alias:eim" swaggerignore:"true"`

	ID          string    `bun:"id,pk"                                        json:"id"`
	SHA256      string    `bun:"sha256,notnull"                               json:"sha256"`
	StorageKey  string    `bun:"storage_key,notnull"                          json:"storage_key"`
	URL         string    `bun:"url,notnull"                                  json:"url"`
	Width       int       `bun:"width,notnull"                                json:"width"`
	Height      int       `bun:"height,notnull"                               json:"height"`
	Bytes       int       `bun:"bytes,notnull"                                json:"bytes"`
	ContentType string    `bun:"content_type,notnull"                         json:"content_type"`
	Alt         string    `bun:"alt,notnull"                                  json:"alt"`
	UploadedBy  string    `bun:"uploaded_by,notnull"                          json:"uploaded_by"`
	CreatedAt   time.Time `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
}
