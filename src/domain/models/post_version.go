package models

import (
	"time"

	"github.com/uptrace/bun"
)

type PostVersion struct {
	bun.BaseModel `bun:"table:post_versions,alias:pv" swaggerignore:"true"`
	TenantScoped  // tenant_id column + central scoping hooks

	ID            string `bun:"id,pk"                                        json:"id"`
	PostID        string `bun:"post_id,notnull"                              json:"post_id"`
	VersionNumber int    `bun:"version_number,notnull"                       json:"version_number"`
	Content       string `bun:"content,notnull"                              json:"content"`
	Note          string `bun:"note,notnull"                                 json:"note"`
	Creator       string `bun:"creator,notnull"                              json:"creator"`
	// CreatedBy is the person whose action saved the version: the editor,
	// the one the assistant worked for, or the one who submitted it for a
	// system snapshot. Empty for versions saved before it was kept, and for
	// background work no one started.
	CreatedBy string `bun:"created_by,nullzero"                          json:"created_by,omitempty"`
	// PlatformPostType is the post type the version was saved with, kept by
	// the saves that change it (a split into a thread, a clone, a restore) so
	// that restoring the version brings it back. Empty when the save kept the
	// type, and for versions saved before it was kept.
	PlatformPostType string    `bun:"platform_post_type,nullzero"                  json:"platform_post_type,omitempty"`
	CreatedAt        time.Time `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
}

// Creator values for a PostVersion (matched by the post_versions_creator_check
// constraint). "system" marks the CON-251 "what went out" snapshots, distinct
// from human ("user") and assistant content edits.
const (
	PostVersionCreatorUser      = "user"
	PostVersionCreatorAssistant = "assistant"
	PostVersionCreatorSystem    = "system"
)

// Notes carried by the CON-251 system snapshots: the content is captured once
// when it is submitted to the publisher and again when publication is
// confirmed, so a published post keeps a durable record of what actually left
// Ogen rather than an assumption.
const (
	PostVersionNoteSubmitted = "Submitted for scheduled publishing"
	PostVersionNotePublished = "Published"
	// PostVersionNoteMarkedReady marks the content the author moved to ready
	// for publish: the version the automatic quality assessment scores.
	PostVersionNoteMarkedReady = "Marked ready for publish"
	// PostVersionNoteInitial marks the copy the post assistant snapshots
	// before its first change: the post as it was, not a person's edit.
	PostVersionNoteInitial = "Initial version"
	// PostVersionNoteAdaptationBase marks the snapshot of an original's
	// current text taken when an adaptation is made from it and no version
	// holds that text yet.
	PostVersionNoteAdaptationBase = "Adaptations made from this version"
	// PostVersionNoteCarriedOver marks an adaptation's copy after an edit of
	// its original was carried over into it.
	PostVersionNoteCarriedOver = "Carried over from the original"
)

// IsSystemSnapshot reports whether v is a CON-251 system-authored "what went
// out" record, as opposed to a user/assistant content edit. Snapshot creation
// dedups against it (together with a note + content match) so the record is
// written once per submit/publish and never suppressed by a matching-content
// user edit sitting at the head.
func (v *PostVersion) IsSystemSnapshot() bool {
	return v != nil && v.Creator == PostVersionCreatorSystem
}
