package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// BroadcastFunnel counts a broadcast's emails, from its email log. Each
// stage counts the emails that reached it or later.
type BroadcastFunnel struct {
	Sent         int `bun:"sent"`
	Delivered    int `bun:"delivered"`
	Opened       int `bun:"opened"`
	Clicked      int `bun:"clicked"`
	Unsubscribed int `bun:"unsubscribed"`
	Bounced      int `bun:"bounced"`
	Complained   int `bun:"complained"`
	TopicOff     int `bun:"topic_off"`
	Suppressed   int `bun:"suppressed"`
	Unconfirmed  int `bun:"unconfirmed"`
	Stopped      int `bun:"stopped"`
	Failed       int `bun:"failed"`
}

// TierFunnel is the funnel of the contacts whose first live workspace is on
// one tier; TierID is empty for contacts with none.
type TierFunnel struct {
	TierID       string `bun:"tier_id"`
	TierName     string `bun:"tier_name"`
	Sent         int    `bun:"sent"`
	Opened       int    `bun:"opened"`
	Clicked      int    `bun:"clicked"`
	Unsubscribed int    `bun:"unsubscribed"`
}

// LinkCount is how many of a broadcast's emails clicked one link.
type LinkCount struct {
	URL    string `bun:"url"`
	Clicks int    `bun:"clicks"`
}

// SentEmailFilter pages the Sent log newest first.
type SentEmailFilter struct {
	BroadcastID     string
	Topic           string
	Statuses        []models.EmailLogStatus
	From, To        time.Time
	Recipient       string
	Limit           int
	CursorCreatedAt time.Time
	CursorID        string
}

// SentEmailRow is one Sent log row: the email and what it was sent as.
type SentEmailRow struct {
	models.EmailLog `bun:",extend"`

	BroadcastName string `bun:"broadcast_name"`
	Subject       string `bun:"subject"`
	ContactName   string `bun:"contact_name"`
	WorkspaceName string `bun:"workspace_name"`
}

// EmailBroadcastReportRepository reads what broadcasts did from the email
// log. Test sends carry no broadcast, so nothing here counts them.
type EmailBroadcastReportRepository interface {
	Funnel(ctx context.Context, broadcastID string) (BroadcastFunnel, error)
	// FirstOpens counts the first opens per bucket of width from start, for
	// buckets buckets.
	FirstOpens(ctx context.Context, broadcastID string, start time.Time, width time.Duration, buckets int) ([]int, error)
	// Links counts the emails that clicked each link, most clicked first.
	Links(ctx context.Context, broadcastID string, limit int) ([]LinkCount, error)
	Tiers(ctx context.Context, broadcastID string) ([]TierFunnel, error)
	// Previous is the broadcast started last before b as the same topic;
	// sql.ErrNoRows when there is none.
	Previous(ctx context.Context, b *models.EmailBroadcast) (*models.EmailBroadcast, error)
	// SentEmails pages the Sent log: broadcast email, newest first.
	SentEmails(ctx context.Context, f SentEmailFilter) ([]SentEmailRow, error)
	// SentEmail is one Sent log email; sql.ErrNoRows when id is no
	// broadcast's email.
	SentEmail(ctx context.Context, id string) (*models.EmailLog, error)
}

type emailBroadcastReportRepository struct {
	db *bun.DB
}

// NewEmailBroadcastReportRepository returns a Bun-backed report reader.
func NewEmailBroadcastReportRepository(db *bun.DB) EmailBroadcastReportRepository {
	return &emailBroadcastReportRepository{db: db}
}

// unsubscribedSQL is whether log l's own link turned its topic off: the
// contact's current choice for the topic is off and names this email.
const unsubscribedSQL = `EXISTS (SELECT 1 FROM email_contacts uc WHERE uc.id = l.contact_id
	AND uc.topics -> l.topic ->> 'email_log_id' = l.id AND (uc.topics -> l.topic ->> 'on') = 'false')`

func eventSQL(typ models.EmailEventType) string {
	return `(l.status = '` + string(models.StatusForEvent(typ)) + `' OR EXISTS (SELECT 1 FROM email_events ev WHERE ev.email_log_id = l.id AND ev.type = '` + string(typ) + `'))`
}

func (r *emailBroadcastReportRepository) Funnel(ctx context.Context, broadcastID string) (BroadcastFunnel, error) {
	var out BroadcastFunnel
	err := r.db.NewSelect().TableExpr("email_logs AS l").
		ColumnExpr("count(*) FILTER (WHERE l.status IN (?)) AS sent", bun.List(sentStatuses)).
		ColumnExpr("count(*) FILTER (WHERE l.delivered_at IS NOT NULL) AS delivered").
		ColumnExpr("count(*) FILTER (WHERE l.first_opened_at IS NOT NULL) AS opened").
		ColumnExpr("count(*) FILTER (WHERE l.clicks_count > 0) AS clicked").
		ColumnExpr("count(*) FILTER (WHERE "+unsubscribedSQL+") AS unsubscribed").
		ColumnExpr("count(*) FILTER (WHERE "+eventSQL(models.EmailEventBounced)+") AS bounced").
		ColumnExpr("count(*) FILTER (WHERE "+eventSQL(models.EmailEventComplained)+") AS complained").
		ColumnExpr("count(*) FILTER (WHERE l.status = ?) AS topic_off", models.EmailLogSkippedTopicOff).
		ColumnExpr("count(*) FILTER (WHERE l.status = ?) AS suppressed", models.EmailLogSkippedSuppressed).
		ColumnExpr("count(*) FILTER (WHERE l.status = ?) AS unconfirmed", models.EmailLogSkippedUnconfirmed).
		ColumnExpr("count(*) FILTER (WHERE l.status = ?) AS stopped", models.EmailLogSkippedStopped).
		ColumnExpr("count(*) FILTER (WHERE l.status IN (?)) AS failed", bun.List([]models.EmailLogStatus{models.EmailLogFailed, models.EmailLogSkippedDisabled})).
		Where("l.broadcast_id = ?", broadcastID).Scan(ctx, &out)
	return out, err
}

func (r *emailBroadcastReportRepository) FirstOpens(ctx context.Context, broadcastID string, start time.Time, width time.Duration, buckets int) ([]int, error) {
	var rows []struct {
		Bucket int `bun:"bucket"`
		N      int `bun:"n"`
	}
	end := start.Add(width * time.Duration(buckets))
	err := r.db.NewSelect().TableExpr("email_logs AS l").
		ColumnExpr("floor(extract(epoch FROM l.first_opened_at - ?::timestamptz) / ?)::int AS bucket", start, width.Seconds()).
		ColumnExpr("count(*) AS n").
		Where("l.broadcast_id = ?", broadcastID).
		Where("l.first_opened_at >= ? AND l.first_opened_at < ?", start, end).
		GroupExpr("bucket").Scan(ctx, &rows)
	out := make([]int, buckets)
	for _, row := range rows {
		if row.Bucket >= 0 && row.Bucket < buckets {
			out[row.Bucket] = row.N
		}
	}
	return out, err
}

func (r *emailBroadcastReportRepository) Links(ctx context.Context, broadcastID string, limit int) ([]LinkCount, error) {
	var out []LinkCount
	err := r.db.NewSelect().TableExpr("email_events AS ev").
		Join("JOIN email_logs AS l ON l.id = ev.email_log_id").
		ColumnExpr("ev.metadata ->> 'link' AS url").
		ColumnExpr("count(DISTINCT l.id) AS clicks").
		Where("l.broadcast_id = ?", broadcastID).
		Where("ev.type = ?", models.EmailEventClicked).
		Where("ev.metadata ->> 'link' IS NOT NULL").
		GroupExpr("url").OrderExpr("clicks DESC, url").Limit(limit).Scan(ctx, &out)
	return out, err
}

// firstTierSQL is the tier of the contact's first live workspace.
const firstTierSQL = `(SELECT tn.tier_id FROM email_contacts fc JOIN users u ON u.account_id = fc.account_id
	JOIN tenants tn ON tn.id = u.tenant_id AND tn.deleted_at IS NULL
	WHERE fc.id = l.contact_id ORDER BY u.created_at, u.id LIMIT 1)`

func (r *emailBroadcastReportRepository) Tiers(ctx context.Context, broadcastID string) ([]TierFunnel, error) {
	var out []TierFunnel
	err := r.db.NewRaw(`SELECT COALESCE(x.tier_id, '') AS tier_id, COALESCE(tt.name, '') AS tier_name,
		count(*) FILTER (WHERE x.status IN (?)) AS sent,
		count(*) FILTER (WHERE x.first_opened_at IS NOT NULL) AS opened,
		count(*) FILTER (WHERE x.clicks_count > 0) AS clicked,
		count(*) FILTER (WHERE x.unsubscribed) AS unsubscribed
		FROM (SELECT l.status, l.first_opened_at, l.clicks_count, `+firstTierSQL+` AS tier_id, `+unsubscribedSQL+` AS unsubscribed
		      FROM email_logs l WHERE l.broadcast_id = ?) x
		LEFT JOIN tenant_tiers tt ON tt.id = x.tier_id
		GROUP BY 1, 2 ORDER BY sent DESC, tier_name`, bun.List(sentStatuses), broadcastID).Scan(ctx, &out)
	return out, err
}

func (r *emailBroadcastReportRepository) Previous(ctx context.Context, b *models.EmailBroadcast) (*models.EmailBroadcast, error) {
	if b.StartedAt == nil || b.Topic == "" {
		return nil, sql.ErrNoRows
	}
	prev := new(models.EmailBroadcast)
	err := r.db.NewSelect().Model(prev).
		Where("eb.topic = ?", b.Topic).
		Where("eb.id <> ?", b.ID).
		Where("eb.started_at < ?", *b.StartedAt).
		OrderExpr("eb.started_at DESC").Limit(1).Scan(ctx)
	if err != nil {
		return nil, err
	}
	return prev, nil
}

// contactWorkspaceSQL is the name of the contact's first live workspace.
const contactWorkspaceSQL = `(SELECT tn.name FROM email_contacts wc JOIN users u ON u.account_id = wc.account_id
	JOIN tenants tn ON tn.id = u.tenant_id AND tn.deleted_at IS NULL
	WHERE wc.id = el.contact_id ORDER BY u.created_at, u.id LIMIT 1)`

func (r *emailBroadcastReportRepository) SentEmails(ctx context.Context, f SentEmailFilter) ([]SentEmailRow, error) {
	var rows []SentEmailRow
	q := r.db.NewSelect().Model(&rows).
		ColumnExpr("el.*").
		ColumnExpr("COALESCE(eb.name, '') AS broadcast_name").
		ColumnExpr("COALESCE(bd.subject, eb.subject, '') AS subject").
		ColumnExpr("COALESCE(ec.name, '') AS contact_name").
		ColumnExpr("COALESCE(" + contactWorkspaceSQL + ", '') AS workspace_name").
		Join("JOIN email_broadcasts AS eb ON eb.id = el.broadcast_id").
		Join("LEFT JOIN email_bodies AS bd ON bd.email_log_id = el.id").
		Join("LEFT JOIN email_contacts AS ec ON ec.id = el.contact_id").
		Where("el.broadcast_id IS NOT NULL")
	if f.BroadcastID != "" {
		q = q.Where("el.broadcast_id = ?", f.BroadcastID)
	}
	if f.Topic != "" {
		q = q.Where("el.topic = ?", f.Topic)
	}
	if len(f.Statuses) > 0 {
		q = q.Where("el.status IN (?)", bun.List(f.Statuses))
	}
	if !f.From.IsZero() {
		q = q.Where("el.created_at >= ?", f.From)
	}
	if !f.To.IsZero() {
		q = q.Where("el.created_at < ?", f.To)
	}
	if f.Recipient != "" {
		q = q.Where(`el.to_email ILIKE ? ESCAPE '\'`, "%"+escapeLike(f.Recipient)+"%")
	}
	if f.CursorID != "" {
		q = q.Where("(el.created_at, el.id) < (?, ?)", f.CursorCreatedAt, f.CursorID)
	}
	if f.Limit > 0 {
		q = q.Limit(f.Limit)
	}
	return rows, q.OrderExpr("el.created_at DESC, el.id DESC").Scan(ctx)
}

func (r *emailBroadcastReportRepository) SentEmail(ctx context.Context, id string) (*models.EmailLog, error) {
	l := new(models.EmailLog)
	err := r.db.NewSelect().Model(l).Where("id = ?", id).Where("broadcast_id IS NOT NULL").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	return l, err
}
