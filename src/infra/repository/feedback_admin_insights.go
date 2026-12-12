package repository

import (
	"context"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// FeedbackReplyAwaiting is an item whose latest reply its tester hasn't seen:
// the item, the tester's current membership and that reply.
type FeedbackReplyAwaiting struct {
	models.Feedback `bun:",extend"`

	MemberID         string    `bun:"member_id,scanonly"`
	ReplyID          string    `bun:"reply_id,scanonly"`
	ReplyBody        string    `bun:"reply_body,scanonly"`
	ReplyAuthorLabel string    `bun:"reply_author_label,scanonly"`
	ReplyAt          time.Time `bun:"reply_at,scanonly"`
}

// FeedbackInsightsFilter scopes Insights: items created in [From, To) for the
// range figures, of workspaces in TierIDs or GroupIDs and of Types when set.
type FeedbackInsightsFilter struct {
	From, To time.Time
	GroupIDs []string
	TierIDs  []string
	Types    []string
}

// FeedbackCount is a key and how many items it has.
type FeedbackCount struct {
	Key   string `bun:"key"`
	Count int    `bun:"count"`
}

// FeedbackWeek is one week's items by type.
type FeedbackWeek struct {
	Start  time.Time
	ByType map[string]int
}

// FeedbackWorkspaceCount is a workspace's items in range.
type FeedbackWorkspaceCount struct {
	TenantID  string
	Name      string
	Count     int
	ByType    map[string]int
	AvgRating float64
}

// FeedbackIssueCount is a Linear issue and the feedback linked to it.
type FeedbackIssueCount struct {
	Key       string `bun:"key"`
	Title     string `bun:"title"`
	URL       string `bun:"url"`
	StateType string `bun:"state_type"`
	Testers   int    `bun:"testers"`
	OpenItems int    `bun:"open_items"`
}

// FeedbackInsights is the inbox's numbers.
type FeedbackInsights struct {
	Open, New                int
	Received, ReceivedBefore int
	Closed, ClosedWithReply  int
	MedianFirstReplySeconds  int64
	AvgRating                float64
	RatingCount              int
	ByGroup, BySource        []FeedbackCount
	TopTags, RejectReasons   []FeedbackCount
	Weekly                   []FeedbackWeek
	TopWorkspaces            []FeedbackWorkspaceCount
	TopIssues                []FeedbackIssueCount
}

const insightsTop = 10

func (r *feedbackAdminRepository) RepliesAwaitingEmail(ctx context.Context, repliedBefore time.Time, limit int) ([]FeedbackReplyAwaiting, error) {
	ctx = adminCtx(ctx)
	var rows []FeedbackReplyAwaiting
	err := r.db.NewSelect().Model(&rows).
		ColumnExpr("fb.*").
		ColumnExpr("mu.id AS member_id").
		ColumnExpr("lr.id AS reply_id, lr.body AS reply_body, lr.author_label AS reply_author_label, lr.created_at AS reply_at").
		Join("JOIN users AS mu ON mu.account_id = fb.account_id AND mu.tenant_id = fb.tenant_id").
		Join(`JOIN LATERAL (SELECT m.id, m.body, m.author_label, m.created_at FROM feedback_messages AS m
			WHERE m.feedback_id = fb.id AND NOT m.internal AND NOT m.silent
			ORDER BY m.created_at DESC, m.id DESC LIMIT 1) AS lr ON true`).
		Where("fb.status IN (?)", bun.List(models.OpenFeedbackStatuses)).
		Where("lr.created_at < ?", repliedBefore).
		Where("(fb.tester_seen_at IS NULL OR fb.tester_seen_at < lr.created_at)").
		Where("(fb.reply_email_sent_at IS NULL OR fb.reply_email_sent_at < lr.created_at)").
		OrderExpr("lr.created_at, fb.id").
		Limit(limit).
		Scan(ctx)
	return rows, err
}

func (r *feedbackAdminRepository) MarkReplyEmailSent(ctx context.Context, sent map[string]time.Time) error {
	if len(sent) == 0 {
		return nil
	}
	values := make([]string, 0, len(sent))
	args := make([]any, 0, 2*len(sent))
	for id, at := range sent {
		values = append(values, "(?, ?::timestamptz)")
		args = append(args, id, at)
	}
	_, err := r.db.NewRaw("UPDATE feedback AS fb SET reply_email_sent_at = v.at FROM (VALUES "+
		strings.Join(values, ", ")+") AS v(id, at) WHERE fb.id = v.id", args...).
		Exec(adminCtx(ctx))
	return err
}

func (r *feedbackAdminRepository) UpdateSettings(ctx context.Context, s models.FeedbackSettings) (models.FeedbackSettings, error) {
	s.ID = true
	_, err := r.db.NewUpdate().Model(&s).
		Column("prompts", "assistant_thumbs", "attachment_retention_days", "sign_as").
		Set("updated_at = now()").
		Where("fbs.id").
		Returning("*").
		Exec(ctx)
	return s, err
}

// insightsScope is the FROM and WHERE every Insights query shares: items
// joined to their workspace, narrowed by tier, group and type.
func insightsScope(f FeedbackInsightsFilter) (string, []any) {
	var b strings.Builder
	var args []any
	b.WriteString(" FROM feedback AS fb JOIN tenants AS tn ON tn.id = fb.tenant_id WHERE true")
	if len(f.TierIDs) > 0 {
		b.WriteString(" AND tn.tier_id IN (?)")
		args = append(args, bun.List(f.TierIDs))
	}
	if len(f.GroupIDs) > 0 {
		b.WriteString(" AND EXISTS (SELECT 1 FROM tenant_group_assignments AS sga WHERE sga.tenant_id = fb.tenant_id AND sga.group_id IN (?))")
		args = append(args, bun.List(f.GroupIDs))
	}
	if len(f.Types) > 0 {
		b.WriteString(" AND fb.type IN (?)")
		args = append(args, bun.List(f.Types))
	}
	return b.String(), args
}

func (r *feedbackAdminRepository) Insights(ctx context.Context, f FeedbackInsightsFilter) (FeedbackInsights, error) {
	ctx = adminCtx(ctx)
	var out FeedbackInsights
	steps := []func(context.Context, FeedbackInsightsFilter, *FeedbackInsights) error{
		r.insightTiles, r.insightGroups, r.insightWeekly, r.insightSources,
		r.insightTags, r.insightRejects, r.insightWorkspaces, r.insightIssues,
	}
	for _, step := range steps {
		if err := step(ctx, f, &out); err != nil {
			return FeedbackInsights{}, err
		}
	}
	return out, nil
}

func (r *feedbackAdminRepository) insightTiles(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	scope, args := insightsScope(f)
	before := f.From.Add(-f.To.Sub(f.From))
	inRange := "fb.created_at >= ? AND fb.created_at < ?"
	var row struct {
		Open            int     `bun:"open"`
		New             int     `bun:"new"`
		Received        int     `bun:"received"`
		ReceivedBefore  int     `bun:"received_before"`
		Closed          int     `bun:"closed"`
		ClosedWithReply int     `bun:"closed_with_reply"`
		Median          float64 `bun:"median"`
		AvgRating       float64 `bun:"avg_rating"`
		RatingCount     int     `bun:"rating_count"`
	}
	q := `SELECT
		count(*) FILTER (WHERE fb.status IN (?)) AS open,
		count(*) FILTER (WHERE fb.status = 'new') AS new,
		count(*) FILTER (WHERE ` + inRange + `) AS received,
		count(*) FILTER (WHERE ` + inRange + `) AS received_before,
		count(*) FILTER (WHERE fb.closed_at >= ? AND fb.closed_at < ?) AS closed,
		count(*) FILTER (WHERE fb.closed_at >= ? AND fb.closed_at < ? AND fb.first_reply_at IS NOT NULL) AS closed_with_reply,
		COALESCE(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM fb.first_reply_at - fb.created_at))
			FILTER (WHERE ` + inRange + ` AND fb.first_reply_at IS NOT NULL), 0) AS median,
		COALESCE(avg(fb.rating) FILTER (WHERE ` + inRange + `), 0) AS avg_rating,
		count(fb.rating) FILTER (WHERE ` + inRange + `) AS rating_count` + scope
	all := append([]any{
		bun.List(models.OpenFeedbackStatuses),
		f.From, f.To, before, f.From, f.From, f.To, f.From, f.To,
		f.From, f.To, f.From, f.To, f.From, f.To,
	}, args...)
	if err := r.db.NewRaw(q, all...).Scan(ctx, &row); err != nil {
		return err
	}
	out.Open, out.New, out.Received, out.ReceivedBefore = row.Open, row.New, row.Received, row.ReceivedBefore
	out.Closed, out.ClosedWithReply = row.Closed, row.ClosedWithReply
	out.MedianFirstReplySeconds = int64(row.Median)
	out.AvgRating, out.RatingCount = row.AvgRating, row.RatingCount
	return nil
}

// counts runs a "key, count" query over the filtered items, joined with join
// and narrowed by extra (with extraArgs).
func (r *feedbackAdminRepository) counts(ctx context.Context, f FeedbackInsightsFilter, key, join, extra string, extraArgs []any, limit int) ([]FeedbackCount, error) {
	scope, args := insightsScope(f)
	from, where, _ := strings.Cut(scope, " WHERE ")
	q := "SELECT " + key + " AS key, count(*) AS count" + from + join + " WHERE " + where + extra +
		" GROUP BY 1 ORDER BY 2 DESC, 1"
	args = append(args, extraArgs...)
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	var rows []FeedbackCount
	err := r.db.NewRaw(q, args...).Scan(ctx, &rows)
	return rows, err
}

func (r *feedbackAdminRepository) insightGroups(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	var err error
	out.ByGroup, err = r.counts(ctx, f, "COALESCE(g.name, 'other')",
		" LEFT JOIN tenant_group_assignments AS ga ON ga.tenant_id = fb.tenant_id LEFT JOIN tenant_groups AS g ON g.id = ga.group_id",
		rangeClause, []any{f.From, f.To}, 0)
	return err
}

func (r *feedbackAdminRepository) insightSources(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	var err error
	out.BySource, err = r.counts(ctx, f, "fb.source", "", rangeClause, []any{f.From, f.To}, 0)
	return err
}

func (r *feedbackAdminRepository) insightTags(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	var err error
	out.TopTags, err = r.counts(ctx, f, "t.tag", " JOIN feedback_tags AS t ON t.feedback_id = fb.id",
		" AND fb.status IN (?)", []any{bun.List(models.OpenFeedbackStatuses)}, insightsTop)
	return err
}

func (r *feedbackAdminRepository) insightRejects(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	scope, args := insightsScope(f)
	from, where, _ := strings.Cut(scope, " WHERE ")
	q := "SELECT e.reason AS key, count(*) AS count" + from +
		" JOIN feedback_events AS e ON e.feedback_id = fb.id WHERE " + where +
		" AND e.kind = 'status' AND e.to_status = 'rejected' AND e.created_at >= ? AND e.created_at < ?" +
		" GROUP BY 1 ORDER BY 2 DESC, 1"
	return r.db.NewRaw(q, append(args, f.From, f.To)...).Scan(ctx, &out.RejectReasons)
}

func (r *feedbackAdminRepository) insightWeekly(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	// To is exclusive: the last week shown is the one holding its last instant.
	start := weekStart(f.From)
	if earliest := weekStart(f.To.Add(-time.Nanosecond)).AddDate(0, 0, -7*7); earliest.Before(start) {
		start = earliest
	}
	scope, args := insightsScope(f)
	q := `SELECT date_trunc('week', fb.created_at AT TIME ZONE 'UTC') AS week, fb.type AS type, count(*) AS count` + scope +
		" AND fb.created_at >= ? AND fb.created_at < ? GROUP BY 1, 2"
	var rows []struct {
		Week  time.Time `bun:"week"`
		Type  string    `bun:"type"`
		Count int       `bun:"count"`
	}
	if err := r.db.NewRaw(q, append(args, start, f.To)...).Scan(ctx, &rows); err != nil {
		return err
	}
	byWeek := map[time.Time]map[string]int{}
	for _, row := range rows {
		w := time.Date(row.Week.Year(), row.Week.Month(), row.Week.Day(), 0, 0, 0, 0, time.UTC)
		if byWeek[w] == nil {
			byWeek[w] = map[string]int{}
		}
		byWeek[w][row.Type] = row.Count
	}
	for w := start; w.Before(f.To); w = w.AddDate(0, 0, 7) {
		out.Weekly = append(out.Weekly, FeedbackWeek{Start: w, ByType: byWeek[w]})
	}
	return nil
}

func (r *feedbackAdminRepository) insightWorkspaces(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	scope, args := insightsScope(f)
	q := `SELECT fb.tenant_id, tn.name, count(*) AS count, COALESCE(avg(fb.rating), 0) AS avg_rating,
		count(*) FILTER (WHERE fb.type = 'bug') AS bugs, count(*) FILTER (WHERE fb.type = 'idea') AS ideas,
		count(*) FILTER (WHERE fb.type = 'question') AS questions, count(*) FILTER (WHERE fb.type = 'praise') AS praise` + scope +
		rangeClause + " GROUP BY 1, 2 ORDER BY 3 DESC, 2 LIMIT ?"
	var rows []struct {
		TenantID  string  `bun:"tenant_id"`
		Name      string  `bun:"name"`
		Count     int     `bun:"count"`
		AvgRating float64 `bun:"avg_rating"`
		Bugs      int     `bun:"bugs"`
		Ideas     int     `bun:"ideas"`
		Questions int     `bun:"questions"`
		Praise    int     `bun:"praise"`
	}
	if err := r.db.NewRaw(q, append(args, f.From, f.To, insightsTop)...).Scan(ctx, &rows); err != nil {
		return err
	}
	for _, row := range rows {
		out.TopWorkspaces = append(out.TopWorkspaces, FeedbackWorkspaceCount{
			TenantID: row.TenantID, Name: row.Name, Count: row.Count, AvgRating: row.AvgRating,
			ByType: map[string]int{"bug": row.Bugs, "idea": row.Ideas, "question": row.Questions, "praise": row.Praise},
		})
	}
	return nil
}

// insightIssues ranks the Linear issues by how many testers' feedback links
// to them, over all of the filtered workspaces' items.
func (r *feedbackAdminRepository) insightIssues(ctx context.Context, f FeedbackInsightsFilter, out *FeedbackInsights) error {
	scope, args := insightsScope(f)
	from, where, _ := strings.Cut(scope, " WHERE ")
	// An issue's title, URL and state are the ones Harbor synced last.
	q := `SELECT k.key, d.title, d.url, d.state_type, k.testers, k.open_items FROM (SELECT l.key,
		count(DISTINCT fb.account_id) AS testers,
		count(DISTINCT fb.id) FILTER (WHERE fb.status IN (?)) AS open_items` +
		from + " JOIN feedback_issue_links AS l ON l.feedback_id = fb.id WHERE " + where +
		` GROUP BY l.key) AS k
		JOIN LATERAL (SELECT title, url, state_type FROM feedback_issue_links
			WHERE key = k.key ORDER BY synced_at DESC, feedback_id DESC LIMIT 1) AS d ON true
		ORDER BY 5 DESC, 6 DESC, 1 LIMIT ?`
	all := append([]any{bun.List(models.OpenFeedbackStatuses)}, args...)
	return r.db.NewRaw(q, append(all, insightsTop)...).Scan(ctx, &out.TopIssues)
}

// rangeClause narrows to items created in [From, To); its args are the two
// times.
const rangeClause = " AND fb.created_at >= ? AND fb.created_at < ?"

// weekStart is the Monday 00:00 UTC of t's ISO week.
func weekStart(t time.Time) time.Time {
	t = t.UTC()
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}
