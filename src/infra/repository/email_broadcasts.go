package repository

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ErrBroadcastState is a change the broadcast's status doesn't allow: an
// edit of a broadcast that isn't a draft, a cancel of one that isn't
// scheduled, a stop of one that is done.
var ErrBroadcastState = errors.New("broadcast: its status doesn't allow this")

// BroadcastListFilter pages broadcasts newest first. Empty fields match
// everything.
type BroadcastListFilter struct {
	Statuses        []models.BroadcastStatus
	Query           string
	Limit           int
	CursorCreatedAt time.Time
	CursorID        string
}

// BroadcastTotals counts a broadcast's emails by how far they got.
type BroadcastTotals struct {
	BroadcastID string `bun:"broadcast_id"`
	Sent        int    `bun:"sent"`
	Delivered   int    `bun:"delivered"`
	Opened      int    `bun:"opened"`
	Clicked     int    `bun:"clicked"`
	NotSent     int    `bun:"not_sent"`
}

// TxFunc runs inside a broadcast change's transaction, to queue or withdraw
// the jobs that go with it.
type TxFunc func(ctx context.Context, tx *sql.Tx) error

// EmailBroadcastRepository stores broadcasts. Broadcasts are global, not
// tenant-scoped.
type EmailBroadcastRepository interface {
	List(ctx context.Context, f BroadcastListFilter) ([]models.EmailBroadcast, error)
	// Get returns one broadcast; sql.ErrNoRows when unknown.
	Get(ctx context.Context, id string) (*models.EmailBroadcast, error)
	Create(ctx context.Context, b *models.EmailBroadcast) error
	// UpdateDraft replaces a draft's editable fields. sql.ErrNoRows when
	// unknown, ErrBroadcastState when not a draft.
	UpdateDraft(ctx context.Context, b *models.EmailBroadcast) error
	// DeleteDraft deletes a draft, as UpdateDraft.
	DeleteDraft(ctx context.Context, id string) error
	// Schedule turns a draft to scheduled for at under run runID, and runs
	// enqueue in the same transaction. Errors as UpdateDraft.
	Schedule(ctx context.Context, id, runID, actor string, at time.Time, enqueue TxFunc) (*models.EmailBroadcast, error)
	// Cancel turns a scheduled broadcast back to a draft and runs withdraw,
	// with the run's outbox id, in the same transaction. Errors as
	// UpdateDraft.
	Cancel(ctx context.Context, id, actor string, withdraw func(ctx context.Context, tx *sql.Tx, outboxID string) error) (*models.EmailBroadcast, error)
	// Stop stops a scheduled or sending broadcast. Errors as UpdateDraft.
	Stop(ctx context.Context, id, actor string, at time.Time) (*models.EmailBroadcast, error)
	// StartSending and FinishSending move a broadcast of run runID on; a
	// broadcast in another run or status is left as it is.
	StartSending(ctx context.Context, id, runID string, at time.Time) error
	FinishSending(ctx context.Context, id, runID string, at time.Time) error
	// ReserveTestSends numbers n more test emails and returns the first
	// number. sql.ErrNoRows when unknown.
	ReserveTestSends(ctx context.Context, id string, n int) (int, error)
	// Totals counts the emails of each broadcast, by id.
	Totals(ctx context.Context, ids []string) (map[string]BroadcastTotals, error)
	// ForReleases maps each release number to its newest broadcast's id.
	ForReleases(ctx context.Context, numbers []int) (map[int]string, error)
	// SavedBlockUse counts, per saved block id, the broadcasts whose
	// content holds a block copied from it.
	SavedBlockUse(ctx context.Context) (map[string]int, error)
}

type emailBroadcastRepository struct {
	db *bun.DB
}

// NewEmailBroadcastRepository returns a Bun-backed EmailBroadcastRepository.
func NewEmailBroadcastRepository(db *bun.DB) EmailBroadcastRepository {
	return &emailBroadcastRepository{db: db}
}

func (r *emailBroadcastRepository) List(ctx context.Context, f BroadcastListFilter) ([]models.EmailBroadcast, error) {
	var out []models.EmailBroadcast
	q := r.db.NewSelect().Model(&out)
	if len(f.Statuses) > 0 {
		q = q.Where("eb.status IN (?)", bun.List(f.Statuses))
	}
	if f.Query != "" {
		like := "%" + escapeLike(f.Query) + "%"
		q = q.Where(`(eb.name ILIKE ? ESCAPE '\' OR eb.subject ILIKE ? ESCAPE '\')`, like, like)
	}
	if f.CursorID != "" {
		q = q.Where("(eb.created_at, eb.id) < (?, ?)", f.CursorCreatedAt, f.CursorID)
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	return out, q.OrderExpr("eb.created_at DESC, eb.id DESC").Scan(ctx)
}

func (r *emailBroadcastRepository) Get(ctx context.Context, id string) (*models.EmailBroadcast, error) {
	b := new(models.EmailBroadcast)
	if err := r.db.NewSelect().Model(b).Where("eb.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func (r *emailBroadcastRepository) Create(ctx context.Context, b *models.EmailBroadcast) error {
	_, err := r.db.NewInsert().Model(b).Returning("*").Exec(ctx)
	return err
}

func (r *emailBroadcastRepository) UpdateDraft(ctx context.Context, b *models.EmailBroadcast) error {
	return r.inState(ctx, b.ID, []models.BroadcastStatus{models.BroadcastDraft}, func(ctx context.Context, tx bun.Tx, _ *models.EmailBroadcast) error {
		_, err := tx.NewUpdate().Model(b).
			Column("name", "label", "subject", "preview_text", "from_name", "reply_to", "topic", "audience_id",
				"content", "content_version", "updated_by").
			Set("updated_at = now()").
			WherePK().Returning("*").Exec(ctx)
		return err
	})
}

func (r *emailBroadcastRepository) DeleteDraft(ctx context.Context, id string) error {
	return r.inState(ctx, id, []models.BroadcastStatus{models.BroadcastDraft}, func(ctx context.Context, tx bun.Tx, _ *models.EmailBroadcast) error {
		_, err := tx.NewDelete().Model((*models.EmailBroadcast)(nil)).Where("id = ?", id).Exec(ctx)
		return err
	})
}

func (r *emailBroadcastRepository) Schedule(ctx context.Context, id, runID, actor string, at time.Time, enqueue TxFunc) (*models.EmailBroadcast, error) {
	out := new(models.EmailBroadcast)
	err := r.inState(ctx, id, []models.BroadcastStatus{models.BroadcastDraft}, func(ctx context.Context, tx bun.Tx, _ *models.EmailBroadcast) error {
		if _, err := tx.NewUpdate().Model(out).
			Set("status = ?", models.BroadcastScheduled).
			Set("scheduled_at = ?", at).
			Set("outbox_id = ?", runID).
			Set("updated_by = ?", actor).
			Set("updated_at = now()").
			Where("id = ?", id).Returning("*").Exec(ctx); err != nil {
			return err
		}
		return enqueue(ctx, tx.Tx)
	})
	return out, err
}

func (r *emailBroadcastRepository) Cancel(ctx context.Context, id, actor string, withdraw func(ctx context.Context, tx *sql.Tx, outboxID string) error) (*models.EmailBroadcast, error) {
	out := new(models.EmailBroadcast)
	err := r.inState(ctx, id, []models.BroadcastStatus{models.BroadcastScheduled}, func(ctx context.Context, tx bun.Tx, cur *models.EmailBroadcast) error {
		if err := withdraw(ctx, tx.Tx, cur.OutboxID); err != nil {
			return err
		}
		_, err := tx.NewUpdate().Model(out).
			Set("status = ?", models.BroadcastDraft).
			Set("scheduled_at = NULL").
			Set("outbox_id = NULL").
			Set("updated_by = ?", actor).
			Set("updated_at = now()").
			Where("id = ?", id).Returning("*").Exec(ctx)
		return err
	})
	return out, err
}

func (r *emailBroadcastRepository) Stop(ctx context.Context, id, actor string, at time.Time) (*models.EmailBroadcast, error) {
	out := new(models.EmailBroadcast)
	err := r.inState(ctx, id, []models.BroadcastStatus{models.BroadcastScheduled, models.BroadcastSending}, func(ctx context.Context, tx bun.Tx, _ *models.EmailBroadcast) error {
		_, err := tx.NewUpdate().Model(out).
			Set("status = ?", models.BroadcastStopped).
			Set("finished_at = ?", at).
			Set("updated_by = ?", actor).
			Set("updated_at = now()").
			Where("id = ?", id).Returning("*").Exec(ctx)
		return err
	})
	return out, err
}

// inState runs fn in a transaction holding the broadcast's row lock, when
// its status is one of allowed.
func (r *emailBroadcastRepository) inState(ctx context.Context, id string, allowed []models.BroadcastStatus, fn func(ctx context.Context, tx bun.Tx, cur *models.EmailBroadcast) error) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		cur := new(models.EmailBroadcast)
		if err := tx.NewSelect().Model(cur).Where("eb.id = ?", id).For("UPDATE").Scan(ctx); err != nil {
			return err
		}
		if !slices.Contains(allowed, cur.Status) {
			return ErrBroadcastState
		}
		return fn(ctx, tx, cur)
	})
}

func (r *emailBroadcastRepository) StartSending(ctx context.Context, id, runID string, at time.Time) error {
	_, err := r.db.NewUpdate().Model((*models.EmailBroadcast)(nil)).
		Set("status = ?", models.BroadcastSending).
		Set("started_at = COALESCE(started_at, ?)", at).
		Set("updated_at = now()").
		Where("id = ?", id).Where("outbox_id = ?", runID).Where("status = ?", models.BroadcastScheduled).
		Exec(ctx)
	return err
}

func (r *emailBroadcastRepository) FinishSending(ctx context.Context, id, runID string, at time.Time) error {
	_, err := r.db.NewUpdate().Model((*models.EmailBroadcast)(nil)).
		Set("status = ?", models.BroadcastSent).
		Set("finished_at = ?", at).
		Set("updated_at = now()").
		Where("id = ?", id).Where("outbox_id = ?", runID).Where("status = ?", models.BroadcastSending).
		Exec(ctx)
	return err
}

func (r *emailBroadcastRepository) ReserveTestSends(ctx context.Context, id string, n int) (int, error) {
	var next int
	err := r.db.NewUpdate().Model((*models.EmailBroadcast)(nil)).
		Set("test_sends = test_sends + ?", n).
		Where("id = ?", id).
		Returning("test_sends").Scan(ctx, &next)
	return next - n + 1, err
}

// sentStatuses are the email_logs statuses of an email the provider took.
var sentStatuses = []models.EmailLogStatus{
	models.EmailLogSent, models.EmailLogDelivered, models.EmailLogOpened, models.EmailLogClicked,
	models.EmailLogBounced, models.EmailLogComplained,
}

func (r *emailBroadcastRepository) Totals(ctx context.Context, ids []string) (map[string]BroadcastTotals, error) {
	out := map[string]BroadcastTotals{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []BroadcastTotals
	err := r.db.NewSelect().TableExpr("email_logs AS l").
		ColumnExpr("l.broadcast_id").
		ColumnExpr("count(*) FILTER (WHERE l.status IN (?)) AS sent", bun.List(sentStatuses)).
		ColumnExpr("count(*) FILTER (WHERE l.delivered_at IS NOT NULL) AS delivered").
		ColumnExpr("count(*) FILTER (WHERE l.first_opened_at IS NOT NULL) AS opened").
		ColumnExpr("count(*) FILTER (WHERE l.clicks_count > 0) AS clicked").
		ColumnExpr("count(*) FILTER (WHERE l.status NOT IN (?)) AS not_sent", bun.List(sentStatuses)).
		Where("l.broadcast_id IN (?)", bun.List(ids)).
		GroupExpr("l.broadcast_id").Scan(ctx, &rows)
	for _, t := range rows {
		out[t.BroadcastID] = t
	}
	return out, err
}

func (r *emailBroadcastRepository) ForReleases(ctx context.Context, numbers []int) (map[int]string, error) {
	out := map[int]string{}
	if len(numbers) == 0 {
		return out, nil
	}
	var rows []struct {
		Number int    `bun:"release_number"`
		ID     string `bun:"id"`
	}
	err := r.db.NewSelect().TableExpr("email_broadcasts AS eb").
		DistinctOn("eb.release_number").
		ColumnExpr("eb.release_number, eb.id").
		Where("eb.release_number IN (?)", bun.List(numbers)).
		OrderExpr("eb.release_number, eb.created_at DESC").Scan(ctx, &rows)
	for _, row := range rows {
		out[row.Number] = row.ID
	}
	return out, err
}

// savedFromPath finds every savedFrom prop in a document. It is bound, not
// written into the query, because a jsonpath filter's ? is bun's placeholder.
const savedFromPath = `$.** ? (@.savedFrom.type() == "string").savedFrom`

func (r *emailBroadcastRepository) SavedBlockUse(ctx context.Context) (map[string]int, error) {
	var rows []struct {
		ID string `bun:"saved_from"`
		N  int    `bun:"n"`
	}
	err := r.db.NewRaw(`SELECT saved_from, count(DISTINCT id) AS n FROM (
		SELECT eb.id, jsonb_path_query(eb.content, ?::jsonpath) #>> '{}' AS saved_from
		FROM email_broadcasts eb) used GROUP BY saved_from`, savedFromPath).Scan(ctx, &rows)
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		out[row.ID] = row.N
	}
	return out, err
}
