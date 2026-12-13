package repository

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

var (
	// ErrFeedbackAttachmentInvalid is an attachment id on create that is
	// unknown, another account's, already bound, or purged.
	ErrFeedbackAttachmentInvalid = errors.New("feedback attachment is not available")
	// ErrPromptAnswered is an answer to a prompt the user already answered.
	ErrPromptAnswered = errors.New("prompt already answered")
	// ErrAssistantReportExists is a second report by one account on one
	// Assistant answer.
	ErrAssistantReportExists = errors.New("this answer was already reported")
)

// assistantReportKey keeps one report per Assistant answer and account.
const assistantReportKey = "feedback_assistant_report_key"

// FeedbackState narrows a list to open, closed or all items.
type FeedbackState string

const (
	FeedbackStateAll    FeedbackState = "all"
	FeedbackStateOpen   FeedbackState = "open"
	FeedbackStateClosed FeedbackState = "closed"
)

// FeedbackListFilter pages an account's items newest activity first. The
// cursor is the last row's (ActivityAt, ID). Limit is taken as given (zero
// is 20); callers bound it.
type FeedbackListFilter struct {
	State          FeedbackState
	Limit          int
	CursorActivity time.Time
	CursorID       string
}

// FeedbackSummary is a list row: the item and how many public replies it has.
type FeedbackSummary struct {
	models.Feedback `bun:",extend"`

	ReplyCount int `bun:"reply_count,scanonly"`
}

// FeedbackCounts are an account's items in a tenant: all of them, the open
// ones, and those with public activity the tester hasn't opened since.
type FeedbackCounts struct {
	All    int
	Open   int
	Unread int
}

// FeedbackTimeline is what a tester sees of an item's history: replies (never
// internal notes) and status changes.
type FeedbackTimeline struct {
	Messages []models.FeedbackMessage
	Events   []models.FeedbackEvent
}

// FeedbackRepository stores the feedback users send. Reads for a tester are
// by account in the context's tenant.
type FeedbackRepository interface {
	// Create inserts f and binds attachmentIDs to it in one transaction. Each
	// id must be an unbound, unpurged attachment of f.AccountID, otherwise
	// nothing is written and the error is ErrFeedbackAttachmentInvalid. f's
	// Number and timestamps are filled from the insert.
	Create(ctx context.Context, f *models.Feedback, attachmentIDs []string) error
	// ListMine pages the account's items in the context's tenant.
	ListMine(ctx context.Context, accountID string, f FeedbackListFilter) ([]FeedbackSummary, error)
	// CountMine counts the account's items in the context's tenant.
	CountMine(ctx context.Context, accountID string) (FeedbackCounts, error)
	// GetMine loads one of the account's items; sql.ErrNoRows when it is not
	// theirs or not in the context's tenant.
	GetMine(ctx context.Context, id, accountID string) (*models.Feedback, error)
	// MarkSeen records that the tester has read an item's activity up to
	// through: the item's own activity_at as the read saw it, so activity
	// that lands after the read stays unread. Seen never moves back.
	MarkSeen(ctx context.Context, id string, through time.Time) error
	// Attachments lists the files bound to an item, oldest first.
	Attachments(ctx context.Context, feedbackID string) ([]models.FeedbackAttachment, error)
	// PublicTimeline reads an item's replies and status changes.
	PublicTimeline(ctx context.Context, feedbackID string) (FeedbackTimeline, error)
	// Original loads the item a duplicate was merged into, with its public
	// timeline. The original may be another workspace's, so this read is not
	// tenant-scoped: callers show only its status and timeline.
	Original(ctx context.Context, id string) (*models.Feedback, FeedbackTimeline, error)
	// TenantRefs reports whether a campaign and a post with these ids exist in
	// the context's tenant (deleted ones included). An empty id reports false.
	TenantRefs(ctx context.Context, campaignID, postID string) (campaign, post bool, err error)
	// Settings reads the platform's feedback settings.
	Settings(ctx context.Context) (models.FeedbackSettings, error)

	// PendingUpload loads a feedback upload the user presigned in the
	// context's tenant; sql.ErrNoRows when there is none.
	PendingUpload(ctx context.Context, uploadID, userID string) (*models.PendingUpload, error)
	// FinalizeAttachment consumes the upload's pending record and inserts
	// att, unbound, in one transaction: ErrPendingUploadGone when the record
	// is gone (swept, or finalized concurrently).
	FinalizeAttachment(ctx context.Context, uploadID string, att *models.FeedbackAttachment) error
	// RecordSavedCopy points the upload's pending record at the copy a
	// finalize saved, so a retry resumes from it and the sweep finds it;
	// ErrPendingUploadGone when the record is gone.
	RecordSavedCopy(ctx context.Context, uploadID, key, contentType string) error
	// Attachment loads one of the account's attachments; sql.ErrNoRows when
	// there is none.
	Attachment(ctx context.Context, id, accountID string) (*models.FeedbackAttachment, error)
	// AttachmentsToPurge lists up to limit sent attachments created before
	// cutoff and not yet purged, oldest first. Under a system context it
	// spans every tenant.
	AttachmentsToPurge(ctx context.Context, cutoff time.Time, limit int) ([]models.FeedbackAttachment, error)
	// OrphanAttachments lists up to limit attachments never sent and created
	// before cutoff, oldest first. Under a system context it spans every
	// tenant.
	OrphanAttachments(ctx context.Context, cutoff time.Time, limit int) ([]models.FeedbackAttachment, error)
	// PurgeAttachment marks a sent attachment purged and runs remove under the
	// row's lock; a remove error rolls the mark back. False when it was
	// already purged.
	PurgeAttachment(ctx context.Context, a *models.FeedbackAttachment, remove func(context.Context) error) (bool, error)
	// DeleteOrphanAttachment deletes an attachment that is still unsent and
	// runs remove under the row's lock; a remove error rolls the delete back.
	// False when it was sent or deleted meanwhile.
	DeleteOrphanAttachment(ctx context.Context, a *models.FeedbackAttachment, remove func(context.Context) error) (bool, error)

	// AssistantReport loads the account's report on an Assistant answer;
	// sql.ErrNoRows when there is none.
	AssistantReport(ctx context.Context, messageID, accountID string) (*models.Feedback, error)
	// UpdateNew replaces the message and details of an item that is still
	// new; false when it isn't (the Ogen team may be on it).
	UpdateNew(ctx context.Context, id, message string, details models.JSONMap) (bool, error)

	// PromptStates lists the user's prompt states.
	PromptStates(ctx context.Context, userID string) ([]models.FeedbackPromptState, error)
	// MarkPromptShown stamps when the user was first shown the prompt.
	MarkPromptShown(ctx context.Context, userID, key string) error
	// MarkPromptDismissed stamps that the user dismissed the prompt, and that
	// it was shown if that wasn't recorded.
	MarkPromptDismissed(ctx context.Context, userID, key string) error
	// PromptFacts reads what the prompt rules need about the user.
	PromptFacts(ctx context.Context, userID string) (FeedbackPromptFacts, error)
}

// FeedbackPromptFacts is what decides which prompts are due for a user.
type FeedbackPromptFacts struct {
	// PublishedPost: the user created a post that was published.
	PublishedPost bool
	// LiveCampaign: the workspace has a campaign scheduled, active or
	// completed.
	LiveCampaign bool
	// MemberSince is when the user joined the workspace.
	MemberSince time.Time
}

type feedbackRepository struct {
	db *bun.DB
}

// NewFeedbackRepository returns the bun-backed FeedbackRepository.
func NewFeedbackRepository(db *bun.DB) FeedbackRepository {
	return &feedbackRepository{db: db}
}

func (r *feedbackRepository) Create(ctx context.Context, f *models.Feedback, attachmentIDs []string) error {
	if f.ID == "" {
		id, err := models.NewID()
		if err != nil {
			return err
		}
		f.ID = id
	}
	if f.Details == nil {
		f.Details = models.JSONMap{}
	}
	if f.Context == nil {
		f.Context = models.JSONMap{}
	}
	ids := slices.Compact(slices.Sorted(slices.Values(attachmentIDs)))
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewInsert().Model(f).
			ExcludeColumn("number", "activity_at", "created_at", "updated_at").
			Returning("number, activity_at, created_at, updated_at").
			Exec(ctx); err != nil {
			if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "23505" && pgErr.ConstraintName == assistantReportKey {
				return ErrAssistantReportExists
			}
			return err
		}
		if f.PromptKey != nil && f.UserID != nil {
			if err := claimPromptAnswer(ctx, tx, *f.UserID, *f.PromptKey); err != nil {
				return err
			}
		}
		if len(ids) == 0 {
			return nil
		}
		res, err := tx.NewUpdate().Model((*models.FeedbackAttachment)(nil)).
			Set("feedback_id = ?", f.ID).
			Where("fba.id IN (?)", bun.List(ids)).
			Where("fba.account_id = ?", f.AccountID).
			Where("fba.feedback_id IS NULL").
			Where("fba.purged_at IS NULL").
			Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); int(n) != len(ids) {
			return ErrFeedbackAttachmentInvalid
		}
		return nil
	})
}

func (r *feedbackRepository) ListMine(ctx context.Context, accountID string, f FeedbackListFilter) ([]FeedbackSummary, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = 20
	}
	var rows []FeedbackSummary
	q := r.db.NewSelect().Model(&rows).
		ColumnExpr("fb.*").
		ColumnExpr(`(SELECT count(*) FROM feedback_messages AS m
			WHERE m.feedback_id = fb.id AND NOT m.internal) AS reply_count`).
		Where("fb.account_id = ?", accountID)
	switch f.State {
	case FeedbackStateOpen:
		q = q.Where("fb.status IN (?)", bun.List(models.OpenFeedbackStatuses))
	case FeedbackStateClosed:
		q = q.Where("fb.status NOT IN (?)", bun.List(models.OpenFeedbackStatuses))
	}
	if !f.CursorActivity.IsZero() && f.CursorID != "" {
		q = q.Where("(fb.activity_at, fb.id) < (?, ?)", f.CursorActivity, f.CursorID)
	}
	if err := q.OrderExpr("fb.activity_at DESC, fb.id DESC").Limit(limit).Scan(ctx); err != nil {
		return nil, err
	}
	return rows, nil
}

func (r *feedbackRepository) CountMine(ctx context.Context, accountID string) (FeedbackCounts, error) {
	var c FeedbackCounts
	err := r.db.NewSelect().Model((*models.Feedback)(nil)).
		ColumnExpr("count(*)").
		ColumnExpr("count(*) FILTER (WHERE fb.status IN (?))", bun.List(models.OpenFeedbackStatuses)).
		ColumnExpr("count(*) FILTER (WHERE fb.activity_at > COALESCE(fb.tester_seen_at, fb.created_at))").
		Where("fb.account_id = ?", accountID).
		Scan(ctx, &c.All, &c.Open, &c.Unread)
	return c, err
}

func (r *feedbackRepository) GetMine(ctx context.Context, id, accountID string) (*models.Feedback, error) {
	f := new(models.Feedback)
	err := r.db.NewSelect().Model(f).
		Where("fb.id = ?", id).
		Where("fb.account_id = ?", accountID).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (r *feedbackRepository) MarkSeen(ctx context.Context, id string, through time.Time) error {
	_, err := r.db.NewUpdate().Model((*models.Feedback)(nil)).
		Set("tester_seen_at = GREATEST(COALESCE(fb.tester_seen_at, ?), ?)", through, through).
		Where("fb.id = ?", id).
		Exec(ctx)
	return err
}

func (r *feedbackRepository) Attachments(ctx context.Context, feedbackID string) ([]models.FeedbackAttachment, error) {
	var rows []models.FeedbackAttachment
	err := r.db.NewSelect().Model(&rows).
		Where("fba.feedback_id = ?", feedbackID).
		OrderExpr("fba.created_at, fba.id").
		Scan(ctx)
	return rows, err
}

func (r *feedbackRepository) PublicTimeline(ctx context.Context, feedbackID string) (FeedbackTimeline, error) {
	var t FeedbackTimeline
	if err := r.db.NewSelect().Model(&t.Messages).
		Where("fbm.feedback_id = ?", feedbackID).
		Where("NOT fbm.internal").
		OrderExpr("fbm.created_at, fbm.id").
		Scan(ctx); err != nil {
		return FeedbackTimeline{}, err
	}
	if err := r.db.NewSelect().Model(&t.Events).
		Where("fbe.feedback_id = ?", feedbackID).
		Where("fbe.kind = ?", models.FeedbackEventStatus).
		OrderExpr("fbe.created_at, fbe.id").
		Scan(ctx); err != nil {
		return FeedbackTimeline{}, err
	}
	return t, nil
}

func (r *feedbackRepository) Original(ctx context.Context, id string) (*models.Feedback, FeedbackTimeline, error) {
	// An item can be merged into another workspace's: read the original
	// across tenants, then its timeline in its own tenant.
	sys := tenantctx.WithSystem(tenantctx.With(ctx, ""))
	f := new(models.Feedback)
	if err := r.db.NewSelect().Model(f).Where("fb.id = ?", id).Scan(sys); err != nil {
		return nil, FeedbackTimeline{}, err
	}
	t, err := r.PublicTimeline(tenantctx.With(ctx, f.TenantID), f.ID)
	if err != nil {
		return nil, FeedbackTimeline{}, err
	}
	return f, t, nil
}

func (r *feedbackRepository) TenantRefs(ctx context.Context, campaignID, postID string) (campaign, post bool, err error) {
	if campaignID != "" {
		campaign, err = RowsExist(ctx, r.db.NewSelect().Model((*models.Campaign)(nil)).Where("c.id = ?", campaignID))
		if err != nil {
			return false, false, err
		}
	}
	if postID != "" {
		post, err = RowsExist(ctx, r.db.NewSelect().Model((*models.Post)(nil)).Where("po.id = ?", postID))
		if err != nil {
			return false, false, err
		}
	}
	return campaign, post, nil
}

func (r *feedbackRepository) Settings(ctx context.Context) (models.FeedbackSettings, error) {
	var s models.FeedbackSettings
	err := r.db.NewSelect().Model(&s).Where("fbs.id").Limit(1).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return models.DefaultFeedbackSettings(), nil
	}
	return s, err
}

func (r *feedbackRepository) PendingUpload(ctx context.Context, uploadID, userID string) (*models.PendingUpload, error) {
	u := new(models.PendingUpload)
	err := r.db.NewSelect().Model(u).
		Where("pu.id = ?", uploadID).
		Where("pu.created_by = ?", userID).
		Where("pu.post_id IS NULL").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (r *feedbackRepository) FinalizeAttachment(ctx context.Context, uploadID string, att *models.FeedbackAttachment) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := tx.NewDelete().Model((*models.PendingUpload)(nil)).Where("pu.id = ?", uploadID).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrPendingUploadGone
		}
		_, err = tx.NewInsert().Model(att).ExcludeColumn("created_at").Returning("created_at").Exec(ctx)
		return err
	})
}

func (r *feedbackRepository) RecordSavedCopy(ctx context.Context, uploadID, key, contentType string) error {
	res, err := r.db.NewUpdate().Model((*models.PendingUpload)(nil)).
		Set("s3_key = ?", key).
		Set("content_type = ?", contentType).
		Where("pu.id = ?", uploadID).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrPendingUploadGone
	}
	return nil
}

func (r *feedbackRepository) Attachment(ctx context.Context, id, accountID string) (*models.FeedbackAttachment, error) {
	a := new(models.FeedbackAttachment)
	err := r.db.NewSelect().Model(a).
		Where("fba.id = ?", id).
		Where("fba.account_id = ?", accountID).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *feedbackRepository) AttachmentsToPurge(ctx context.Context, cutoff time.Time, limit int) ([]models.FeedbackAttachment, error) {
	var rows []models.FeedbackAttachment
	err := r.db.NewSelect().Model(&rows).
		Where("fba.feedback_id IS NOT NULL").
		Where("fba.purged_at IS NULL").
		Where("fba.created_at < ?", cutoff).
		OrderExpr("fba.created_at, fba.id").
		Limit(limit).
		Scan(ctx)
	return rows, err
}

func (r *feedbackRepository) OrphanAttachments(ctx context.Context, cutoff time.Time, limit int) ([]models.FeedbackAttachment, error) {
	var rows []models.FeedbackAttachment
	err := r.db.NewSelect().Model(&rows).
		Where("fba.feedback_id IS NULL").
		Where("fba.created_at < ?", cutoff).
		OrderExpr("fba.created_at, fba.id").
		Limit(limit).
		Scan(ctx)
	return rows, err
}

func (r *feedbackRepository) PurgeAttachment(ctx context.Context, a *models.FeedbackAttachment, remove func(context.Context) error) (bool, error) {
	return r.settleAttachment(ctx, a, remove, func(ctx context.Context, tx bun.Tx) (sql.Result, error) {
		return tx.NewUpdate().Model((*models.FeedbackAttachment)(nil)).
			Set("purged_at = now()").
			Where("fba.id = ?", a.ID).
			Where("fba.purged_at IS NULL").
			Exec(ctx)
	})
}

func (r *feedbackRepository) DeleteOrphanAttachment(ctx context.Context, a *models.FeedbackAttachment, remove func(context.Context) error) (bool, error) {
	return r.settleAttachment(ctx, a, remove, func(ctx context.Context, tx bun.Tx) (sql.Result, error) {
		return tx.NewDelete().Model((*models.FeedbackAttachment)(nil)).
			Where("fba.id = ?", a.ID).
			Where("fba.feedback_id IS NULL").
			Exec(ctx)
	})
}

func (r *feedbackRepository) AssistantReport(ctx context.Context, messageID, accountID string) (*models.Feedback, error) {
	f := new(models.Feedback)
	err := r.db.NewSelect().Model(f).
		Where("fb.assistant_message_id = ?", messageID).
		Where("fb.account_id = ?", accountID).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func (r *feedbackRepository) UpdateNew(ctx context.Context, id, message string, details models.JSONMap) (bool, error) {
	res, err := r.db.NewUpdate().Model((*models.Feedback)(nil)).
		Set("message = ?", message).
		Set("details = ?", details).
		Set("updated_at = now()").
		Where("fb.id = ?", id).
		Where("fb.status = ?", models.FeedbackStatusNew).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (r *feedbackRepository) PromptStates(ctx context.Context, userID string) ([]models.FeedbackPromptState, error) {
	var rows []models.FeedbackPromptState
	err := r.db.NewSelect().Model(&rows).Where("fbp.user_id = ?", userID).Scan(ctx)
	return rows, err
}

func (r *feedbackRepository) MarkPromptShown(ctx context.Context, userID, key string) error {
	return upsertPromptState(ctx, r.db, userID, key, "shown_at")
}

func (r *feedbackRepository) MarkPromptDismissed(ctx context.Context, userID, key string) error {
	return upsertPromptState(ctx, r.db, userID, key, "dismissed_at")
}

// upsertPromptState stamps column on the user's prompt state now, and
// shown_at when it isn't set. An earlier shown_at is kept; a dismissal takes
// the latest time.
func upsertPromptState(ctx context.Context, db bun.IDB, userID, key, column string) error {
	now := time.Now().UTC()
	s := &models.FeedbackPromptState{UserID: userID, Key: key, ShownAt: &now}
	if column == "dismissed_at" {
		s.DismissedAt = &now
	}
	q := db.NewInsert().Model(s).
		On("CONFLICT (user_id, key) DO UPDATE").
		Set("shown_at = COALESCE(fbp.shown_at, EXCLUDED.shown_at)")
	if column != "shown_at" {
		q = q.Set(column + " = EXCLUDED." + column)
	}
	_, err := q.Exec(ctx)
	return err
}

// claimPromptAnswer stamps answered_at on the user's prompt, or fails with
// ErrPromptAnswered when it was already answered. A concurrent answer waits
// on the row and then sees it answered, so only one ever commits.
func claimPromptAnswer(ctx context.Context, db bun.IDB, userID, key string) error {
	now := time.Now().UTC()
	s := &models.FeedbackPromptState{UserID: userID, Key: key, ShownAt: &now, AnsweredAt: &now}
	res, err := db.NewInsert().Model(s).
		On("CONFLICT (user_id, key) DO UPDATE").
		Set("shown_at = COALESCE(fbp.shown_at, EXCLUDED.shown_at)").
		Set("answered_at = EXCLUDED.answered_at").
		Where("fbp.answered_at IS NULL").
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrPromptAnswered
	}
	return nil
}

func (r *feedbackRepository) PromptFacts(ctx context.Context, userID string) (FeedbackPromptFacts, error) {
	var f FeedbackPromptFacts
	var err error
	f.PublishedPost, err = RowsExist(ctx, r.db.NewSelect().Model((*models.Post)(nil)).
		Where("po.created_by = ?", userID).
		Where("po.published_at IS NOT NULL"))
	if err != nil {
		return f, err
	}
	f.LiveCampaign, err = RowsExist(ctx, r.db.NewSelect().Model((*models.Campaign)(nil)).
		Where("c.status IN (?)", bun.List([]models.CampaignStatus{models.StatusScheduled, models.StatusActive, models.StatusCompleted})).
		Where("c.deleted_at IS NULL"))
	if err != nil {
		return f, err
	}
	err = r.db.NewSelect().Model((*models.User)(nil)).Column("created_at").
		Where("u.id = ?", userID).Scan(ctx, &f.MemberSince)
	return f, err
}

// settleAttachment runs change on a's row in its tenant and, when it touched
// the row, remove under that row's lock: a remove error rolls change back.
func (r *feedbackRepository) settleAttachment(ctx context.Context, a *models.FeedbackAttachment, remove func(context.Context) error, change func(context.Context, bun.Tx) (sql.Result, error)) (bool, error) {
	ctx = tenantctx.With(ctx, a.TenantID)
	var done bool
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, err := change(ctx, tx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		if err := remove(ctx); err != nil {
			return err
		}
		done = true
		return nil
	})
	return done && err == nil, err
}
