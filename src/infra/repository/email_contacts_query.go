package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ContactQuery picks contacts. Conditions are ANDed filters; Rules are a
// segment's (unsaved) rules; AudienceID keeps an audience's members; Query
// matches a substring of the name or email. Limit and the cursor page a
// List, newest first.
type ContactQuery struct {
	Conditions []models.AudienceCondition
	Rules      *models.AudienceRules
	AudienceID string
	Query      string

	Limit           int
	CursorCreatedAt time.Time
	CursorID        string
}

// ContactRow is a contact with what the contacts list derives for it.
type ContactRow struct {
	models.EmailContact `bun:",extend"`

	Status       string     `bun:"status"`
	LastActiveAt *time.Time `bun:"last_active_at"`
	LastOpenedAt *time.Time `bun:"last_opened_at"`
}

// ContactCounts is how many contacts a query matches, the distinct
// workspaces they belong to, and per active topic how many a send would
// reach.
type ContactCounts struct {
	Total      int
	Workspaces int
	Reach      map[string]int
}

// ContactWorkspace is one membership of an account contact.
type ContactWorkspace struct {
	AccountID       string `bun:"account_id"`
	TenantID        string `bun:"tenant_id"`
	TenantName      string `bun:"tenant_name"`
	UserID          string `bun:"user_id"`
	Role            string `bun:"role"`
	TierID          string `bun:"tier_id"`
	TierName        string `bun:"tier_name"`
	WorkspaceStatus string `bun:"workspace_status"`
	WeeklyOptOut    bool   `bun:"weekly_opt_out"`
}

// where compiles q's selection. An unknown audience is sql.ErrNoRows; bad
// conditions are ErrInvalidCondition.
func (r *emailContactRepository) where(ctx context.Context, q ContactQuery) (sqlPart, error) {
	parts := make([]sqlPart, 0, 4)
	filter, err := compileConditions(q.Conditions, false, false)
	if err != nil {
		return sqlPart{}, err
	}
	parts = append(parts, filter)
	if q.Rules != nil {
		if err := ValidateRules(q.Rules); err != nil {
			return sqlPart{}, err
		}
		rules, _ := compileConditions(q.Rules.Conditions, q.Rules.MatchAny(), true)
		parts = append(parts, rules)
	}
	if s := strings.TrimSpace(q.Query); s != "" {
		like := "%" + escapeLike(s) + "%"
		parts = append(parts, sqlPart{`(ec.email ILIKE ? ESCAPE '\' OR ec.name ILIKE ? ESCAPE '\')`, []any{like, like}})
	}
	if q.AudienceID != "" {
		p, err := r.audienceWhere(ctx, q.AudienceID)
		if err != nil {
			return sqlPart{}, err
		}
		parts = append(parts, p)
	}
	out := sqlPart{}
	sqls := make([]string, 0, len(parts))
	for _, p := range parts {
		sqls = append(sqls, p.sql)
		out.args = append(out.args, p.args...)
	}
	out.sql = strings.Join(sqls, " AND ")
	return out, nil
}

// audienceWhere is membership of one audience: a list's members, or a
// segment's matches.
func (r *emailContactRepository) audienceWhere(ctx context.Context, id string) (sqlPart, error) {
	a := new(models.EmailAudience)
	if err := r.db.NewSelect().Model(a).Where("ea.id = ?", id).Scan(ctx); err != nil {
		return sqlPart{}, err
	}
	if a.Kind == models.AudienceSegment {
		if a.Rules == nil {
			return sqlPart{sql: "FALSE"}, nil
		}
		return compileConditions(a.Rules.Conditions, a.Rules.MatchAny(), true)
	}
	return sqlPart{`EXISTS (SELECT 1 FROM email_audiences a WHERE a.id = ? AND ` + listMemberSQL + `)`, []any{id}}, nil
}

func (r *emailContactRepository) List(ctx context.Context, q ContactQuery) ([]ContactRow, error) {
	w, err := r.where(ctx, q)
	if err != nil {
		return nil, err
	}
	return r.rows(ctx, w, q)
}

func (r *emailContactRepository) GetRow(ctx context.Context, id string) (*ContactRow, error) {
	rows, err := r.rows(ctx, sqlPart{"ec.id = ?", []any{id}}, ContactQuery{})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	return &rows[0], nil
}

// rows reads the contacts w selects with their derived columns, newest
// first, paged by q.
func (r *emailContactRepository) rows(ctx context.Context, w sqlPart, q ContactQuery) ([]ContactRow, error) {
	var rows []ContactRow
	sel := r.db.NewSelect().Model(&rows).
		ColumnExpr("ec.*").
		ColumnExpr("("+contactStatusSQL+") AS status").
		ColumnExpr(lastActiveSQL+" AS last_active_at").
		ColumnExpr(lastOpenedSQL+" AS last_opened_at").
		Where(w.sql, w.args...).
		OrderExpr("ec.created_at DESC, ec.id DESC")
	if q.CursorID != "" {
		sel = sel.Where("(ec.created_at, ec.id) < (?, ?)", q.CursorCreatedAt, q.CursorID)
	}
	if q.Limit > 0 {
		sel = sel.Limit(q.Limit)
	}
	return rows, sel.Scan(ctx)
}

func (r *emailContactRepository) Count(ctx context.Context, q ContactQuery) (ContactCounts, error) {
	w, err := r.where(ctx, q)
	if err != nil {
		return ContactCounts{}, err
	}
	var out ContactCounts
	if out.Total, err = r.total(ctx, w); err != nil {
		return out, err
	}
	if err := r.db.NewSelect().TableExpr("email_contacts AS ec").
		Join("JOIN users AS wu ON wu.account_id = ec.account_id").
		Join("JOIN tenants AS wt ON wt.id = wu.tenant_id AND wt.deleted_at IS NULL").
		ColumnExpr("count(DISTINCT wu.tenant_id)").
		Where(w.sql, w.args...).Scan(ctx, &out.Workspaces); err != nil {
		return out, err
	}
	out.Reach, err = r.reach(ctx, w)
	return out, err
}

func (r *emailContactRepository) Total(ctx context.Context, q ContactQuery) (int, error) {
	w, err := r.where(ctx, q)
	if err != nil {
		return 0, err
	}
	return r.total(ctx, w)
}

func (r *emailContactRepository) Reach(ctx context.Context, q ContactQuery) (map[string]int, error) {
	w, err := r.where(ctx, q)
	if err != nil {
		return nil, err
	}
	return r.reach(ctx, w)
}

func (r *emailContactRepository) total(ctx context.Context, w sqlPart) (int, error) {
	var n int
	err := r.db.NewSelect().TableExpr("email_contacts AS ec").ColumnExpr("count(*)").
		Where(w.sql, w.args...).Scan(ctx, &n)
	return n, err
}

// reach counts the contacts w selects that each active topic reaches.
func (r *emailContactRepository) reach(ctx context.Context, w sqlPart) (map[string]int, error) {
	var rows []struct {
		Key string `bun:"key"`
		N   int    `bun:"n"`
	}
	if err := r.db.NewRaw(`SELECT t.key, count(ec.id) AS n FROM email_topics t
		LEFT JOIN email_contacts ec ON `+w.sql+` AND `+reachableSQL+` AND `+topicOnSQL+`
		WHERE t.archived_at IS NULL GROUP BY t.key`, w.args...).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(rows))
	for _, rc := range rows {
		out[rc.Key] = rc.N
	}
	return out, nil
}

func (r *emailContactRepository) Workspaces(ctx context.Context, accountIDs []string) (map[string][]ContactWorkspace, error) {
	out := map[string][]ContactWorkspace{}
	if len(accountIDs) == 0 {
		return out, nil
	}
	var rows []ContactWorkspace
	err := r.db.NewSelect().TableExpr("users AS u").
		Join("JOIN tenants AS tn ON tn.id = u.tenant_id").
		Join("LEFT JOIN tenant_tiers AS tt ON tt.id = tn.tier_id").
		ColumnExpr("u.account_id, u.tenant_id, tn.name AS tenant_name, u.id AS user_id, u.role").
		ColumnExpr("tn.tier_id, COALESCE(tt.name, '') AS tier_name, tn.status AS workspace_status").
		ColumnExpr("u.weekly_report_opt_out AS weekly_opt_out").
		Where("u.account_id IN (?)", bun.List(accountIDs)).
		OrderExpr("u.created_at, u.id").
		Scan(ctx, &rows)
	for _, w := range rows {
		out[w.AccountID] = append(out[w.AccountID], w)
	}
	return out, err
}

// ImportedContact is a new contact an import creates.
type ImportedContact struct {
	Email string
	Name  string
}

// ExistingByEmail maps each address that already is a contact to its id.
func (r *emailContactRepository) ExistingByEmail(ctx context.Context, db bun.IDB, emails []string) (map[string]string, error) {
	out := map[string]string{}
	for chunk := range slices.Chunk(emails, importChunk) {
		var rows []struct {
			ID    string `bun:"id"`
			Email string `bun:"email"`
		}
		if err := db.NewSelect().TableExpr("email_contacts AS ec").ColumnExpr("ec.id, lower(ec.email) AS email").
			Where("lower(ec.email) IN (?)", bun.List(chunk)).Scan(ctx, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			out[row.Email] = row.ID
		}
	}
	return out, nil
}

// InsertImported creates import contacts with their consent, confirmation
// and topics, skipping any address that became a contact meanwhile. It
// returns the created contacts by address.
func (r *emailContactRepository) InsertImported(ctx context.Context, db bun.IDB, in []ImportedContact, consent models.EmailConsent, confirmedAt *time.Time, topics map[string]models.TopicChoice) (map[string]string, error) {
	created := map[string]string{}
	if topics == nil {
		topics = map[string]models.TopicChoice{}
	}
	for chunk := range slices.Chunk(in, importChunk) {
		rows := make([]models.EmailContact, 0, len(chunk))
		for _, c := range chunk {
			id, err := models.NewID()
			if err != nil {
				return nil, err
			}
			rows = append(rows, models.EmailContact{
				ID: id, Email: NormalizeEmail(c.Email), Name: c.Name, Source: models.ContactSourceImport,
				Consent: &consent, ConfirmedAt: confirmedAt, Topics: topics,
			})
		}
		var made []models.EmailContact
		if err := db.NewInsert().Model(&rows).On("CONFLICT DO NOTHING").Returning("id, email").Scan(ctx, &made); err != nil {
			return nil, err
		}
		for _, m := range made {
			created[m.Email] = m.ID
		}
	}
	return created, nil
}

// FillTopics records choices on contacts only for topics they haven't chosen
// yet: an existing choice always wins.
func (r *emailContactRepository) FillTopics(ctx context.Context, db bun.IDB, ids []string, choices map[string]models.TopicChoice) error {
	if len(ids) == 0 || len(choices) == 0 {
		return nil
	}
	patch, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	for chunk := range slices.Chunk(ids, importChunk) {
		if _, err := db.NewUpdate().Model((*models.EmailContact)(nil)).
			Set("topics = ?::jsonb || topics", string(patch)).
			Set("updated_at = now()").
			Where("id IN (?)", bun.List(chunk)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Confirm marks a pending contact confirmed; a confirmed one keeps its date.
// sql.ErrNoRows when the contact is gone or no longer has address.
func (r *emailContactRepository) Confirm(ctx context.Context, id, address string, at time.Time) error {
	res, err := r.db.NewUpdate().Model((*models.EmailContact)(nil)).
		Set("confirmed_at = COALESCE(confirmed_at, ?)", at).
		Set("updated_at = now()").
		Where("id = ?", id).
		Where("lower(email) = ?", NormalizeEmail(address)).Exec(ctx)
	return oneRow(res, err)
}

// importChunk bounds the rows one import statement carries.
const importChunk = 1000

// BroadcastReach is who an audience reaches as a topic. Each contact counts
// once, under the first reason that keeps them out: suppressed, then
// unconfirmed, then the topic off.
type BroadcastReach struct {
	Total       int `bun:"total"`
	Reachable   int `bun:"reachable"`
	Suppressed  int `bun:"suppressed"`
	Unconfirmed int `bun:"unconfirmed"`
	TopicOff    int `bun:"topic_off"`
}

// suppressedSQL is whether the contact's address is suppressed at all.
const suppressedSQL = `EXISTS (SELECT 1 FROM email_suppressions s WHERE s.email = ec.email)`

func (r *emailContactRepository) BroadcastReach(ctx context.Context, audienceID, topic string) (BroadcastReach, error) {
	var out BroadcastReach
	w, err := r.where(ctx, ContactQuery{AudienceID: audienceID})
	if err != nil {
		return out, err
	}
	err = r.db.NewRaw(`SELECT count(*) AS total,
		count(*) FILTER (WHERE `+suppressedSQL+`) AS suppressed,
		count(*) FILTER (WHERE NOT `+suppressedSQL+` AND ec.confirmed_at IS NULL) AS unconfirmed,
		count(*) FILTER (WHERE `+reachableSQL+` AND NOT COALESCE(t.archived_at IS NULL AND `+topicOnSQL+`, FALSE)) AS topic_off,
		count(*) FILTER (WHERE `+reachableSQL+` AND COALESCE(t.archived_at IS NULL AND `+topicOnSQL+`, FALSE)) AS reachable
		FROM email_contacts ec LEFT JOIN email_topics t ON t.key = ? WHERE `+w.sql, append([]any{topic}, w.args...)...).Scan(ctx, &out)
	return out, err
}

func (r *emailContactRepository) ReachableIDs(ctx context.Context, audienceID, topic, after string, limit int) ([]string, error) {
	if audienceID == "" || topic == "" {
		return nil, nil
	}
	w, err := r.where(ctx, ContactQuery{AudienceID: audienceID})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil // the audience was deleted: it reaches nobody
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	err = r.db.NewRaw(`SELECT ec.id FROM email_contacts ec JOIN email_topics t ON t.key = ? AND t.archived_at IS NULL
		WHERE `+w.sql+` AND `+reachableSQL+` AND `+topicOnSQL+` AND ec.id > ? ORDER BY ec.id LIMIT ?`,
		append(append([]any{topic}, w.args...), after, limit)...).Scan(ctx, &ids)
	return ids, err
}
