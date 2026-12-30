package post_assistant

import (
	"context"

	"github.com/firebase/genkit/go/ai"

	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/vendors/llm"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/analytics"
	"github.com/ogen-app/ogen/src/usecase/notes"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/restore"
	"github.com/ogen-app/ogen/src/usecase/post_actions/schedule"
	"github.com/ogen-app/ogen/src/usecase/qualityauto"
)

// PostAssistantResponse is what the post pack's tools did in a turn, under
// "post" in the assistant's results: the action that labels the turn, the
// fallback reply, the content the edit or restore left, each committed
// tool result, and what a read or an offer found.
type PostAssistantResponse struct {
	Explanation string `json:"explanation"`
	// Action is edited, cloned, restored, scheduled, noted, adapted or
	// carried_over; empty when the turn only read or offered.
	Action string `json:"action" enums:"edited,cloned,restored,scheduled,noted,adapted,carried_over"`
	// UpdatedContent is the post's content after an edit or a restore.
	UpdatedContent string `json:"updatedContent,omitempty"`
	// Lines are, on an edit, the runs of lines it rewrote, added or removed,
	// as they were and as they are, for the thread to strike the old above
	// the new.
	Lines []textdiff.Change `json:"lines,omitempty"`
	// SaveVersion is set when the edit was saved as a version, with its note.
	SaveVersion bool   `json:"saveVersion,omitempty"`
	VersionNote string `json:"versionNote,omitempty"`
	// CloneResult is the clone clonePost created; the post is untouched.
	CloneResult *CloneResultPayload `json:"cloneResult,omitempty"`
	// RestoreResult is the version restoreVersion rolled back to.
	RestoreResult *RestoreResultPayload `json:"restoreResult,omitempty"`
	// ScheduleResult is the schedule schedulePost committed.
	ScheduleResult *ScheduleResultPayload `json:"scheduleResult,omitempty"`
	// NotesCreated are the notes createNote saved. Notes are additive: they
	// may accompany an edit or stand alone as a "noted" turn.
	NotesCreated []NotePayload `json:"notesCreated,omitempty"`
	// AdaptPlan is the drafts adaptPost offered, and Adaptations the drafts
	// a confirmed offer created.
	AdaptPlan   *AdaptPlanPayload   `json:"adaptPlan,omitempty"`
	Adaptations *AdaptationsPayload `json:"adaptations,omitempty"`
	// PieceStats is the post's figures on every platform it went out on.
	PieceStats *PieceStatsPayload `json:"pieceStats,omitempty"`
	// CarryOverPlan is the changes carryOverEdits offered, and CarriedOver
	// what a confirmed offer saved.
	CarryOverPlan *CarryOverPlanPayload `json:"carryOverPlan,omitempty"`
	CarriedOver   *CarriedOverPayload   `json:"carriedOver,omitempty"`
}

// AdaptPlanPayload is an adapt offer: the drafts written from the original
// (sourcePostId, whose text sourceDigest is), how they are scheduled, the
// accounts left out and the targets whose writing failed.
type AdaptPlanPayload struct {
	ProposalID   string         `json:"proposalId"`
	SourcePostID string         `json:"sourcePostId"`
	SourceDigest string         `json:"sourceDigest"`
	Schedule     string         `json:"schedule" enums:"spread,same_time,unscheduled"`
	Targets      []AdaptTarget  `json:"targets"`
	Skipped      []AdaptSkip    `json:"skipped"`
	Failed       []AdaptFailure `json:"failed"`
	// Step counts the drafts written and offered.
	Step *assistantkit.Step `json:"step,omitempty"`
}

// AdaptTarget is an offered draft. ScheduledAt is RFC 3339, null when it
// isn't scheduled; Preview is the start of its copy, without Markdown; Parts
// counts its thread posts or slides, 0 for a single post; Note is a
// constraint on it (see assistantkit.CardAdaptation).
type AdaptTarget struct {
	PlatformID      string  `json:"platformId"`
	PlatformName    string  `json:"platformName"`
	SocialAccountID string  `json:"socialAccountId"`
	AccountName     string  `json:"accountName"`
	PostType        string  `json:"postType"`
	ScheduledAt     *string `json:"scheduledAt"`
	Preview         string  `json:"preview"`
	Chars           int     `json:"chars"`
	Parts           int     `json:"parts"`
	Note            string  `json:"note" enums:",needs_image,needs_video,board_required,caption_limit"`
}

// AdaptSkip is an account adaptPost left out, and why.
type AdaptSkip struct {
	PlatformID      string `json:"platformId"`
	PlatformName    string `json:"platformName"`
	SocialAccountID string `json:"socialAccountId"`
	AccountName     string `json:"accountName"`
	Code            string `json:"code" enums:"account_already_in_piece,reconnect,platform_unavailable,no_source_image"`
}

// AdaptFailure is a target whose draft wasn't written or created.
type AdaptFailure struct {
	PlatformID      string `json:"platformId"`
	SocialAccountID string `json:"socialAccountId"`
	Code            string `json:"code" enums:"writer_failed,thread_too_long,usage_limit_exceeded,account_already_in_piece,timeout,source_changed,internal"`
}

// AdaptationsPayload is what a confirmed adapt offer created, the targets
// that failed, and how much of the offer that is.
type AdaptationsPayload struct {
	Posts  []AdaptedPost  `json:"posts"`
	Failed []AdaptFailure `json:"failed"`
	// Step counts the drafts created.
	Step *assistantkit.Step `json:"step,omitempty"`
	assistantkit.Partial
}

// AdaptedPost is a draft created from the original. ScheduledAt is RFC
// 3339, null when it isn't scheduled.
type AdaptedPost struct {
	PostID          string  `json:"postId"`
	CampaignID      string  `json:"campaignId"`
	Title           string  `json:"title"`
	PlatformID      string  `json:"platformId"`
	SocialAccountID string  `json:"socialAccountId"`
	PostType        string  `json:"postType"`
	Status          string  `json:"status"`
	ScheduledAt     *string `json:"scheduledAt"`
}

// PieceStatsPayload is the post's figures across the platforms it went out
// on: pieceId, null for a post on one platform; data, the analytics read's
// body as is; reason, why there is no data; and the posts not out yet.
type PieceStatsPayload struct {
	PieceID *string                     `json:"pieceId"`
	Data    *analytics.PieceStatsResult `json:"data"`
	Reason  string                      `json:"reason,omitempty"`
	NotOut  []NotOutPost                `json:"notOut"`
}

// NotOutPost is a post of the message that isn't published yet.
type NotOutPost struct {
	PostID     string `json:"postId"`
	PlatformID string `json:"platformId"`
	Status     string `json:"status"`
}

// CarryOverPlanPayload is a carry-over offer: each adaptation of
// originalPostId with the original's change written in, in step with its
// version toVersionId, the adaptations left out and those whose writing
// failed.
type CarryOverPlanPayload struct {
	ProposalID     string          `json:"proposalId"`
	OriginalPostID string          `json:"originalPostId"`
	ToVersionID    string          `json:"toVersionId"`
	Items          []CarryPlanItem `json:"items"`
	Skipped        []CarrySkip     `json:"skipped"`
	Failed         []CarryFailure  `json:"failed"`
	// Step counts the posts offered with a change.
	Step *assistantkit.Step `json:"step,omitempty"`
}

// CarryPlanItem is an adaptation the offer changes: its thread length (0
// for a single post), the 1-based thread posts whose text changes, the runs
// of lines as they are and as they will be, and its length after.
type CarryPlanItem struct {
	PostID          string            `json:"postId"`
	PlatformID      string            `json:"platformId"`
	SocialAccountID string            `json:"socialAccountId"`
	AccountName     string            `json:"accountName"`
	Status          string            `json:"status"`
	ThreadPosts     int               `json:"threadPosts"`
	ChangedPosts    []int             `json:"changedPosts"`
	Lines           []textdiff.Change `json:"lines"`
	Chars           int               `json:"chars"`
}

// CarrySkip is an adaptation left out, and why.
type CarrySkip struct {
	PostID          string `json:"postId"`
	PlatformID      string `json:"platformId,omitempty"`
	SocialAccountID string `json:"socialAccountId,omitempty"`
	Reason          string `json:"reason" enums:"published,scheduled,not_behind,removed,edited"`
}

// CarryFailure is an adaptation whose change wasn't written, or, once the
// offer is confirmed, wasn't saved.
type CarryFailure struct {
	PostID string `json:"postId"`
	Code   string `json:"code" enums:"writer_failed,usage_limit_exceeded,internal"`
}

// CarriedOverPayload is what a confirmed carry-over offer saved, each as a
// new version, the adaptations it left alone and those it couldn't save,
// and how much of the offer that is. Each one left undone is in notMade
// too, its reason the skip's reason or the failure's code.
type CarriedOverPayload struct {
	Saved   []CarriedOverPost `json:"saved"`
	Skipped []CarrySkip       `json:"skipped"`
	Failed  []CarryFailure    `json:"failed"`
	// Step counts the posts saved.
	Step *assistantkit.Step `json:"step,omitempty"`
	assistantkit.Partial
}

// CarriedOverPost is an adaptation saved with the original's change.
type CarriedOverPost struct {
	PostID        string `json:"postId"`
	VersionNumber int    `json:"versionNumber"`
}

// NotePayload describes a note created by the createNote tool this turn.
type NotePayload struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body"`
}

// CloneResultPayload describes the post created by the clonePost tool.
type CloneResultPayload struct {
	NewPostID  string `json:"newPostId"`
	PlatformID string `json:"platformId,omitempty"`
	PostType   string `json:"postType,omitempty"`
	Adapted    bool   `json:"adapted"`
}

// RestoreResultPayload describes the outcome of the restoreVersion tool.
type RestoreResultPayload struct {
	RestoredFromVersion int  `json:"restoredFromVersion"`
	NewVersionNumber    int  `json:"newVersionNumber"`
	NoOp                bool `json:"noOp"`
}

// ScheduleResultPayload describes the outcome of the schedulePost tool.
type ScheduleResultPayload struct {
	ScheduledAt string `json:"scheduledAt"`
	Status      string `json:"status"`
	AutoPublish bool   `json:"autoPublish"`
	Promoted    bool   `json:"promoted"`
}

// PostAssistantRepos bundles the stores the post pack reads and writes.
type PostAssistantRepos struct {
	Posts     repository.PostRepository
	Assets    repository.AssetRepository
	Chunks    repository.AssetChunksRepository
	Campaigns repository.CampaignRepository
	Versions  repository.PostVersionRepository
	// Logs records the status change when writing a planned post's body
	// makes it a draft. nil skips the audit entry.
	Logs repository.PostLogRepository
	// Platforms lets the clonePost tool resolve a platform name (e.g.
	// "Threads") to its ID and surface the available platforms to the
	// model. nil disables cross-platform clone resolution.
	Platforms repository.PlatformRepository
	// Settings backs the workspace-timezone lookup the schedulePost tool
	// uses to resolve and echo times. nil → UTC.
	Settings repository.SettingRepository
	// Allowlist tells the scheduling context whether the post's platform
	// auto-publishes or is manual. nil → everything reads as manual.
	Allowlist repository.AutoPublishAllowlistRepository
	// Attachments backs the readiness summary, so the model can pre-empt a
	// promote-time validation failure. nil omits attachment-based rules.
	Attachments repository.PostAttachmentRepository
	// Notes surfaces the post's notes (draft theses, image prompts, side
	// notes) as context. nil omits them. Writes go through NoteService.
	Notes repository.PostNoteRepository
	// Brands resolves the post's brand voice/audience/guardrails into the
	// editing context. nil falls back to the campaign's own tone.
	Brands repository.BrandRepository
	// Accounts names the accounts of the post's other platforms and backs
	// the accounts adaptPost offers. nil names none and offers none.
	Accounts repository.SocialAccountRepository
}

// Adapting writes and creates the adaptations of a post's original.
type Adapting interface {
	Adapt(ctx context.Context, postID string, in adapt.Input) (*adapt.Result, error)
}

var _ Adapting = (*adapt.Service)(nil)

// CarryingOver writes an original's change into an adaptation, and saves
// it.
type CarryingOver interface {
	CarryOver(ctx context.Context, postID, actor string) (*drift.Proposal, error)
	ApplyCarryOver(ctx context.Context, postID, content, toVersionID, baseDigest, actor string) (int, error)
}

var _ CarryingOver = (*drift.Service)(nil)

// PieceStatsReader reads a post's figures across the platforms it went out
// on: a set's, or one post's alone.
type PieceStatsReader interface {
	PieceStats(ctx context.Context, pieceID string) (*analytics.PieceStatsResult, string, error)
	PostAsPieceStats(ctx context.Context, postID string) (*analytics.PieceStatsResult, string, error)
}

var _ PieceStatsReader = (*analytics.Service)(nil)

// PostAssistantFlowConfig holds the post pack's services and limits.
type PostAssistantFlowConfig struct {
	// Provider resolves the writer's model and call config.
	Provider *llm.Provider
	// Recorder captures the writer's usage; nil disables recording.
	Recorder *usage.Recorder
	// MaxOutputTokens caps the writer's output. 0 falls back to 64000, so
	// a long post is never cut off; only emitted tokens are billed.
	MaxOutputTokens int64
	Embedder        ai.Embedder // nil = semantic search unavailable
	// Hub announces committed work on the post, so its other open tabs
	// refresh. nil = silent.
	Hub eventhub.Hub
	// CloneService, RestoreService, ScheduleService and NoteService back
	// clonePost, restoreVersion, schedulePost and createNote; nil makes
	// that tool refuse.
	CloneService    *clone.Service
	RestoreService  *restore.Service
	ScheduleService *schedule.Service
	NoteService     *notes.Service
	// ThreadSplit saves a post editPost rewrote as a thread (mode thread)
	// or joined into one post (mode single); nil makes those modes refuse.
	ThreadSplit ThreadSplitter
	// QualityAuto queues an automatic quality assessment when an edit is
	// saved as a version. nil queues none.
	QualityAuto *qualityauto.Service
	// Notifier leaves the post's owner a notification when a turn's tools
	// changed the post, for another device or a later return. nil leaves
	// none.
	Notifier *notify.Service
	// Adapt backs adaptPost and createAdaptations, Drift carryOverEdits and
	// applyCarryOver, and PieceStats getPieceStats; nil makes those tools
	// refuse.
	Adapt      Adapting
	Drift      CarryingOver
	PieceStats PieceStatsReader
	// ProfileID is the workspace's Zernio profile, whose connected accounts
	// adaptPost offers; nil offers only the accounts the user names.
	ProfileID func(context.Context) (string, error)
}

// postRemoved is the refusal when the post is deleted while a tool works
// on it: the write then finds no row, or trips the post_id foreign key.
const postRemoved = "This post was deleted while I was working on it, so nothing was saved."

// SSEEventKind names an event the post pack streams through the turn.
type SSEEventKind string

const (
	// SSEEventContentDelta is a fragment of the post the writer is writing.
	SSEEventContentDelta     SSEEventKind = "content_delta"
	SSEEventCloneStarted     SSEEventKind = "clone_started"
	SSEEventCloneComplete    SSEEventKind = "clone_complete"
	SSEEventRestoreStarted   SSEEventKind = "restore_started"
	SSEEventRestoreComplete  SSEEventKind = "restore_complete"
	SSEEventScheduleStarted  SSEEventKind = "schedule_started"
	SSEEventScheduleComplete SSEEventKind = "schedule_complete"
	SSEEventNoteCreated      SSEEventKind = "note_created"

	SSEEventAdaptPlanStarted     SSEEventKind = "adapt_plan_started"
	SSEEventAdaptDraftWritten    SSEEventKind = "adapt_draft_written"
	SSEEventAdaptPlanComplete    SSEEventKind = "adapt_plan_complete"
	SSEEventAdaptStarted         SSEEventKind = "adapt_started"
	SSEEventAdaptDraftCreated    SSEEventKind = "adapt_draft_created"
	SSEEventAdaptComplete        SSEEventKind = "adapt_complete"
	SSEEventCarryOverPlanStarted SSEEventKind = "carry_over_plan_started"
	SSEEventCarryOverPlanDone    SSEEventKind = "carry_over_plan_complete"
	SSEEventCarryOverStarted     SSEEventKind = "carry_over_started"
	SSEEventCarryOverComplete    SSEEventKind = "carry_over_complete"
)

// AdaptPlanStartedEventPayload is emitted when adaptPost starts writing
// total drafts from the original, having left skipped accounts out.
type AdaptPlanStartedEventPayload struct {
	SourcePostID string `json:"sourcePostId"`
	Total        int    `json:"total"`
	Skipped      int    `json:"skipped"`
}

// AdaptDraftWrittenEventPayload is emitted as each draft's writing ends; ok
// is false when it failed.
type AdaptDraftWrittenEventPayload struct {
	PlatformID      string `json:"platformId"`
	SocialAccountID string `json:"socialAccountId"`
	Done            int    `json:"done"`
	Total           int    `json:"total"`
	OK              bool   `json:"ok"`
}

// CountEventPayload is emitted when a confirmed offer starts on total
// items.
type CountEventPayload struct {
	Total int `json:"total"`
}

// AdaptDraftCreatedEventPayload is emitted as each draft is created.
type AdaptDraftCreatedEventPayload struct {
	Post  AdaptedPost `json:"post"`
	Done  int         `json:"done"`
	Total int         `json:"total"`
}

// CarryOverPlanStartedEventPayload is emitted when carryOverEdits starts
// writing total adaptations, having left skipped out.
type CarryOverPlanStartedEventPayload struct {
	Total   int `json:"total"`
	Skipped int `json:"skipped"`
}

// NoteCreatedEventPayload is emitted each time the createNote tool persists a
// note, so the UI can surface it live.
type NoteCreatedEventPayload struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Title string `json:"title,omitempty"`
	Body  string `json:"body"`
}

// CloneStartedEventPayload is emitted when the clonePost tool begins
// creating a clone, so the UI can show progress.
type CloneStartedEventPayload struct {
	TargetPlatform string `json:"targetPlatform,omitempty"`
}

// CloneCompleteEventPayload is emitted once the clone exists, carrying a
// navigable id for the new draft.
type CloneCompleteEventPayload struct {
	NewPostID  string `json:"newPostId"`
	PlatformID string `json:"platformId,omitempty"`
	PostType   string `json:"postType,omitempty"`
	Adapted    bool   `json:"adapted"`
}

// RestoreStartedEventPayload is emitted when the restoreVersion tool
// begins, so the UI can show progress.
type RestoreStartedEventPayload struct {
	TargetVersion int `json:"targetVersion"`
}

// RestoreCompleteEventPayload is emitted once the restore is persisted.
type RestoreCompleteEventPayload struct {
	RestoredFromVersion int  `json:"restoredFromVersion"`
	NewVersionNumber    int  `json:"newVersionNumber"`
	NoOp                bool `json:"noOp"`
}

// ScheduleStartedEventPayload is emitted when the schedulePost tool
// begins committing a schedule, so the UI can show progress.
type ScheduleStartedEventPayload struct {
	ScheduledAt string `json:"scheduledAt"`
	AutoPublish bool   `json:"autoPublish"`
}

// ScheduleCompleteEventPayload is emitted once the schedule is persisted.
type ScheduleCompleteEventPayload struct {
	ScheduledAt string `json:"scheduledAt"`
	Status      string `json:"status"`
	AutoPublish bool   `json:"autoPublish"`
	Promoted    bool   `json:"promoted"`
}

// DeltaEventPayload carries a fragment of a streamed string value.
type DeltaEventPayload struct {
	Delta string `json:"delta"`
}

// OnEventFunc receives the pack's events; nil streams nothing.
type OnEventFunc func(name SSEEventKind, data any)
