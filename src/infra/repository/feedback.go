package repository

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// ErrFeedbackAttachmentInvalid is an attachment id on create that is unknown,
// another account's, already bound, or purged.
var ErrFeedbackAttachmentInvalid = errors.New("feedback attachment is not available")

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
			return err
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
