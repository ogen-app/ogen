package repository

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// FeedbackAdminFilter selects inbox items across every workspace. Zero
// fields don't filter.
type FeedbackAdminFilter struct {
	Statuses        []string
	Types           []string
	Sources         []string
	TenantID        string
	TierIDs         []string
	GroupIDs        []string
	Assignee        string // an email, or FeedbackAssigneeNone
	HasIssue        *bool
	IssueKey        string
	IssueStateTypes []string
	HasAttachments  *bool
	RatingMin       int
	RatingMax       int
	// Query matches the message or the workspace name (case-insensitive), or,
	// as FB-<n> or <n>, the item's number.
	Query       string
	CreatedFrom time.Time
	CreatedTo   time.Time // exclusive
	Tags        []string  // items carrying any of them
}

// FeedbackAssigneeNone selects unassigned items.
const FeedbackAssigneeNone = "none"

// FeedbackSort orders the inbox.
type FeedbackSort string

const (
	FeedbackSortReceivedAsc  FeedbackSort = "received_asc"
	FeedbackSortReceivedDesc FeedbackSort = "received_desc"
	FeedbackSortUpdatedDesc  FeedbackSort = "updated_desc"
)

// Valid reports whether s is a known sort.
func (s FeedbackSort) Valid() bool {
	switch s {
	case FeedbackSortReceivedAsc, FeedbackSortReceivedDesc, FeedbackSortUpdatedDesc:
		return true
	default:
		return false
	}
}

// FeedbackAdminPage is a keyset page: the rows after (CursorAt, CursorID) in
// Sort, at most Limit. CursorAt is created_at, or updated_at for
// FeedbackSortUpdatedDesc.
type FeedbackAdminPage struct {
	Filter   FeedbackAdminFilter
	Sort     FeedbackSort
	Limit    int
	CursorAt time.Time
	CursorID string
}

// FeedbackGroup is a tenant group a workspace belongs to.
type FeedbackGroup struct {
	ID   string `bun:"id"`
	Name string `bun:"name"`
}

// FeedbackAdminRow is an item with what the inbox shows beside it: its
// workspace, the tester's current membership (nil once removed), and its
// groups, tags and issue links.
type FeedbackAdminRow struct {
	models.Feedback `bun:",extend"`

	TenantName     string  `bun:"tenant_name,scanonly"`
	TenantSlug     string  `bun:"tenant_slug,scanonly"`
	TierID         string  `bun:"tier_id,scanonly"`
	TierName       string  `bun:"tier_name,scanonly"`
	MemberID       *string `bun:"member_id,scanonly"`
	MemberRole     *string `bun:"member_role,scanonly"`
	MemberName     *string `bun:"member_name,scanonly"`
	MemberEmail    *string `bun:"member_email,scanonly"`
	HasAttachments bool    `bun:"has_attachments,scanonly"`

	Groups     []FeedbackGroup            `bun:"-"`
	Tags       []string                   `bun:"-"`
	IssueLinks []models.FeedbackIssueLink `bun:"-"`
}

// FeedbackTimelineAll is an item's whole history for an admin: every message,
// internal notes included, and every event.
type FeedbackTimelineAll struct {
	Messages []models.FeedbackMessage
	Events   []models.FeedbackEvent
}

// FeedbackAdminRepository reads feedback for Harbor across every workspace.
// Every read runs unscoped, whatever tenant the context carries.
type FeedbackAdminRepository interface {
	// List pages the inbox.
	List(ctx context.Context, p FeedbackAdminPage) ([]FeedbackAdminRow, error)
	// CountByStatus counts the items f selects per status, ignoring
	// f.Statuses.
	CountByStatus(ctx context.Context, f FeedbackAdminFilter) (map[string]int, error)
	// Get loads one item by id, or by number when id is empty;
	// sql.ErrNoRows when there is none.
	Get(ctx context.Context, id string, number int64) (*FeedbackAdminRow, error)
	// Timeline reads an item's whole history, oldest first.
	Timeline(ctx context.Context, feedbackID string) (FeedbackTimelineAll, error)
	// Duplicates lists the items merged into rootID, oldest first.
	Duplicates(ctx context.Context, rootID string) ([]FeedbackAdminRow, error)
	// ReporterCounts counts what an account sent in a workspace, all and open.
	ReporterCounts(ctx context.Context, accountID, tenantID string) (total, open int, err error)
	// Attachments lists the files bound to an item, oldest first.
	Attachments(ctx context.Context, feedbackID string) ([]models.FeedbackAttachment, error)
	// Attachment loads one attachment; sql.ErrNoRows when there is none.
	Attachment(ctx context.Context, id string) (*models.FeedbackAttachment, error)
	// ByIDs loads items by id, oldest first.
	ByIDs(ctx context.Context, ids []string) ([]FeedbackAdminRow, error)
	// Followers lists the items merged into any of rootIDs.
	Followers(ctx context.Context, rootIDs []string) ([]FeedbackAdminRow, error)

	// SetStatus moves items in one transaction, each under its row lock, and
	// runs deliver before it commits.
	SetStatus(ctx context.Context, ids []string, ch FeedbackStatusChange, deliver FeedbackDeliver) ([]FeedbackChange, error)
	// MarkDuplicate merges ids into the root of originalID and returns the
	// root: sql.ErrNoRows for an unknown original, ErrFeedbackMergeIntoSelf
	// when the root is one of ids.
	MarkDuplicate(ctx context.Context, ids []string, originalID string, a FeedbackActor, notifying bool, deliver FeedbackDeliver) (string, []FeedbackChange, error)
	// Assign sets or, with email "", clears the assignee.
	Assign(ctx context.Context, ids []string, email string, a FeedbackActor) ([]FeedbackChange, error)
	// SetTags replaces an item's tags; sql.ErrNoRows for an unknown item.
	SetTags(ctx context.Context, id string, tags []string, a FeedbackActor) error
	// AddMessage stores a reply or note and, with next, a status change in the
	// same transaction; sql.ErrNoRows for an unknown item.
	AddMessage(ctx context.Context, nm FeedbackNewMessage, next *FeedbackStatusChange, deliver FeedbackDeliver) (*models.FeedbackMessage, *FeedbackChange, error)
	// EditMessage replaces a message's body within window of its creation, by
	// its author only.
	EditMessage(ctx context.Context, id, body string, a FeedbackActor, window time.Duration) (*models.FeedbackMessage, error)
	// SetIssueLinks records Linear issue links in mode.
	SetIssueLinks(ctx context.Context, ids []string, links []models.FeedbackIssueLink, mode FeedbackLinkMode, a FeedbackActor) ([]FeedbackChange, error)

	// RepliesAwaitingEmail lists up to limit open items whose latest reply,
	// written before repliedBefore, their tester hasn't opened and hasn't
	// been emailed about, oldest reply first. A removed tester's items are
	// left out.
	RepliesAwaitingEmail(ctx context.Context, repliedBefore time.Time, limit int) ([]FeedbackReplyAwaiting, error)
	// MarkReplyEmailSent stamps, per item, the time of the reply its tester
	// was emailed about, so only a later reply emails them again.
	MarkReplyEmailSent(ctx context.Context, sent map[string]time.Time) error
	// Insights reads the inbox's numbers.
	Insights(ctx context.Context, f FeedbackInsightsFilter) (FeedbackInsights, error)
	// UpdateSettings replaces the feedback settings and returns them.
	UpdateSettings(ctx context.Context, s models.FeedbackSettings) (models.FeedbackSettings, error)
}

type feedbackAdminRepository struct {
	db *bun.DB
}

// NewFeedbackAdminRepository returns the bun-backed FeedbackAdminRepository.
func NewFeedbackAdminRepository(db *bun.DB) FeedbackAdminRepository {
	return &feedbackAdminRepository{db: db}
}

// adminCtx reads across every workspace: Harbor is the operator.
func adminCtx(ctx context.Context) context.Context {
	return tenantctx.WithSystem(tenantctx.With(ctx, ""))
}

// rowsQuery selects items with their workspace, tier and the tester's
// current membership (by account in the workspace: removal deletes the
// membership, and a re-added tester has a new one).
func rowsQuery(db bun.IDB, rows *[]FeedbackAdminRow) *bun.SelectQuery {
	return db.NewSelect().Model(rows).
		ColumnExpr("fb.*").
		ColumnExpr("tn.name AS tenant_name, tn.slug AS tenant_slug, tn.tier_id AS tier_id").
		ColumnExpr("COALESCE(tt.name, '') AS tier_name").
		ColumnExpr("mu.id AS member_id, mu.role AS member_role, mu.name AS member_name, mu.email AS member_email").
		ColumnExpr("EXISTS (SELECT 1 FROM feedback_attachments AS fa WHERE fa.feedback_id = fb.id) AS has_attachments").
		Join("JOIN tenants AS tn ON tn.id = fb.tenant_id").
		Join("LEFT JOIN tenant_tiers AS tt ON tt.id = tn.tier_id").
		Join("LEFT JOIN users AS mu ON mu.account_id = fb.account_id AND mu.tenant_id = fb.tenant_id")
}

var feedbackNumberQuery = regexp.MustCompile(`^(?i)(?:fb-)?(\d{1,18})$`)

// applyFilter adds f's predicates to q, which joins tenants AS tn.
func applyFilter(q *bun.SelectQuery, f FeedbackAdminFilter, withStatuses bool) *bun.SelectQuery {
	if withStatuses && len(f.Statuses) > 0 {
		q = q.Where("fb.status IN (?)", bun.List(f.Statuses))
	}
	if len(f.Types) > 0 {
		q = q.Where("fb.type IN (?)", bun.List(f.Types))
	}
	if len(f.Sources) > 0 {
		q = q.Where("fb.source IN (?)", bun.List(f.Sources))
	}
	if f.TenantID != "" {
		q = q.Where("fb.tenant_id = ?", f.TenantID)
	}
	if len(f.TierIDs) > 0 {
		q = q.Where("tn.tier_id IN (?)", bun.List(f.TierIDs))
	}
	if len(f.GroupIDs) > 0 {
		q = q.Where(`EXISTS (SELECT 1 FROM tenant_group_assignments AS ga
			WHERE ga.tenant_id = fb.tenant_id AND ga.group_id IN (?))`, bun.List(f.GroupIDs))
	}
	switch {
	case f.Assignee == FeedbackAssigneeNone:
		q = q.Where("fb.assignee_email IS NULL")
	case f.Assignee != "":
		q = q.Where("lower(fb.assignee_email) = lower(?)", f.Assignee)
	}
	q = existsFilter(q, f.HasIssue, "SELECT 1 FROM feedback_issue_links AS il WHERE il.feedback_id = fb.id")
	if f.IssueKey != "" {
		q = q.Where("EXISTS (SELECT 1 FROM feedback_issue_links AS il WHERE il.feedback_id = fb.id AND il.key = ?)", f.IssueKey)
	}
	if len(f.IssueStateTypes) > 0 {
		q = q.Where(`EXISTS (SELECT 1 FROM feedback_issue_links AS il
			WHERE il.feedback_id = fb.id AND il.state_type IN (?))`, bun.List(f.IssueStateTypes))
	}
	q = existsFilter(q, f.HasAttachments, "SELECT 1 FROM feedback_attachments AS fa WHERE fa.feedback_id = fb.id")
	if f.RatingMin > 0 {
		q = q.Where("fb.rating >= ?", f.RatingMin)
	}
	if f.RatingMax > 0 {
		q = q.Where("fb.rating <= ?", f.RatingMax)
	}
	if query := strings.TrimSpace(f.Query); query != "" {
		like := "%" + escapeLike(query) + "%"
		if m := feedbackNumberQuery.FindStringSubmatch(query); m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			q = q.Where(`(fb.number = ? OR fb.message ILIKE ? ESCAPE '\' OR tn.name ILIKE ? ESCAPE '\')`, n, like, like)
		} else {
			q = q.Where(`(fb.message ILIKE ? ESCAPE '\' OR tn.name ILIKE ? ESCAPE '\')`, like, like)
		}
	}
	if !f.CreatedFrom.IsZero() {
		q = q.Where("fb.created_at >= ?", f.CreatedFrom)
	}
	if !f.CreatedTo.IsZero() {
		q = q.Where("fb.created_at < ?", f.CreatedTo)
	}
	if len(f.Tags) > 0 {
		q = q.Where("EXISTS (SELECT 1 FROM feedback_tags AS t WHERE t.feedback_id = fb.id AND t.tag IN (?))", bun.List(f.Tags))
	}
	return q
}

// existsFilter keeps the rows sub selects any (want true) or no (want false)
// row for; nil doesn't filter.
func existsFilter(q *bun.SelectQuery, want *bool, sub string) *bun.SelectQuery {
	switch {
	case want == nil:
		return q
	case *want:
		return q.Where("EXISTS (" + sub + ")")
	default:
		return q.Where("NOT EXISTS (" + sub + ")")
	}
}

func (r *feedbackAdminRepository) List(ctx context.Context, p FeedbackAdminPage) ([]FeedbackAdminRow, error) {
	ctx = adminCtx(ctx)
	var rows []FeedbackAdminRow
	q := applyFilter(rowsQuery(r.db, &rows), p.Filter, true)
	col, dir, cmp := "fb.created_at", "ASC", ">"
	switch p.Sort {
	case FeedbackSortReceivedDesc:
		dir, cmp = "DESC", "<"
	case FeedbackSortUpdatedDesc:
		col, dir, cmp = "fb.updated_at", "DESC", "<"
	}
	if !p.CursorAt.IsZero() && p.CursorID != "" {
		q = q.Where("("+col+", fb.id) "+cmp+" (?, ?)", p.CursorAt, p.CursorID)
	}
	if err := q.OrderExpr(col + " " + dir + ", fb.id " + dir).Limit(p.Limit).Scan(ctx); err != nil {
		return nil, err
	}
	return rows, hydrate(ctx, r.db, rows)
}

func (r *feedbackAdminRepository) CountByStatus(ctx context.Context, f FeedbackAdminFilter) (map[string]int, error) {
	ctx = adminCtx(ctx)
	var counts []struct {
		Status string `bun:"status"`
		N      int    `bun:"n"`
	}
	q := r.db.NewSelect().Model((*models.Feedback)(nil)).
		ColumnExpr("fb.status AS status, count(*) AS n").
		Join("JOIN tenants AS tn ON tn.id = fb.tenant_id")
	if err := applyFilter(q, f, false).GroupExpr("fb.status").Scan(ctx, &counts); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(counts))
	for _, c := range counts {
		out[c.Status] = c.N
	}
	return out, nil
}

func (r *feedbackAdminRepository) Get(ctx context.Context, id string, number int64) (*FeedbackAdminRow, error) {
	ctx = adminCtx(ctx)
	var rows []FeedbackAdminRow
	q := rowsQuery(r.db, &rows)
	if id != "" {
		q = q.Where("fb.id = ?", id)
	} else {
		q = q.Where("fb.number = ?", number)
	}
	if err := q.Limit(1).Scan(ctx); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, sql.ErrNoRows
	}
	if err := hydrate(ctx, r.db, rows); err != nil {
		return nil, err
	}
	return &rows[0], nil
}

func (r *feedbackAdminRepository) Timeline(ctx context.Context, feedbackID string) (FeedbackTimelineAll, error) {
	ctx = adminCtx(ctx)
	var t FeedbackTimelineAll
	if err := r.db.NewSelect().Model(&t.Messages).
		Where("fbm.feedback_id = ?", feedbackID).
		OrderExpr("fbm.created_at, fbm.id").
		Scan(ctx); err != nil {
		return FeedbackTimelineAll{}, err
	}
	if err := r.db.NewSelect().Model(&t.Events).
		Where("fbe.feedback_id = ?", feedbackID).
		OrderExpr("fbe.created_at, fbe.id").
		Scan(ctx); err != nil {
		return FeedbackTimelineAll{}, err
	}
	return t, nil
}

func (r *feedbackAdminRepository) Duplicates(ctx context.Context, rootID string) ([]FeedbackAdminRow, error) {
	ctx = adminCtx(ctx)
	var rows []FeedbackAdminRow
	if err := rowsQuery(r.db, &rows).
		Where("fb.merged_into_id = ?", rootID).
		OrderExpr("fb.created_at, fb.id").
		Scan(ctx); err != nil {
		return nil, err
	}
	return rows, hydrate(ctx, r.db, rows)
}

func (r *feedbackAdminRepository) ReporterCounts(ctx context.Context, accountID, tenantID string) (total, open int, err error) {
	ctx = adminCtx(ctx)
	err = r.db.NewSelect().Model((*models.Feedback)(nil)).
		ColumnExpr("count(*)").
		ColumnExpr("count(*) FILTER (WHERE fb.status IN (?))", bun.List(models.OpenFeedbackStatuses)).
		Where("fb.account_id = ?", accountID).
		Where("fb.tenant_id = ?", tenantID).
		Scan(ctx, &total, &open)
	return total, open, err
}

func (r *feedbackAdminRepository) Attachments(ctx context.Context, feedbackID string) ([]models.FeedbackAttachment, error) {
	ctx = adminCtx(ctx)
	var rows []models.FeedbackAttachment
	err := r.db.NewSelect().Model(&rows).
		Where("fba.feedback_id = ?", feedbackID).
		OrderExpr("fba.created_at, fba.id").
		Scan(ctx)
	return rows, err
}

func (r *feedbackAdminRepository) Attachment(ctx context.Context, id string) (*models.FeedbackAttachment, error) {
	ctx = adminCtx(ctx)
	a := new(models.FeedbackAttachment)
	if err := r.db.NewSelect().Model(a).Where("fba.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

// hydrate fills each row's groups, tags and issue links in three reads.
func hydrate(ctx context.Context, db bun.IDB, rows []FeedbackAdminRow) error {
	if len(rows) == 0 {
		return nil
	}
	ids := make([]string, 0, len(rows))
	tenantIDs := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		tenantIDs = append(tenantIDs, row.TenantID)
	}
	var groups []struct {
		TenantID string `bun:"tenant_id"`
		FeedbackGroup
	}
	if err := db.NewSelect().
		TableExpr("tenant_group_assignments AS ga").
		ColumnExpr("ga.tenant_id, g.id, g.name").
		Join("JOIN tenant_groups AS g ON g.id = ga.group_id").
		Where("ga.tenant_id IN (?)", bun.List(tenantIDs)).
		OrderExpr("g.name").
		Scan(ctx, &groups); err != nil {
		return err
	}
	var tags []models.FeedbackTag
	if err := db.NewSelect().Model(&tags).
		Where("fbt.feedback_id IN (?)", bun.List(ids)).
		OrderExpr("fbt.tag").
		Scan(ctx); err != nil {
		return err
	}
	var links []models.FeedbackIssueLink
	if err := db.NewSelect().Model(&links).
		Where("fbl.feedback_id IN (?)", bun.List(ids)).
		OrderExpr("fbl.key").
		Scan(ctx); err != nil {
		return err
	}
	byTenant := map[string][]FeedbackGroup{}
	for _, g := range groups {
		byTenant[g.TenantID] = append(byTenant[g.TenantID], g.FeedbackGroup)
	}
	tagsByID := map[string][]string{}
	for _, t := range tags {
		tagsByID[t.FeedbackID] = append(tagsByID[t.FeedbackID], t.Tag)
	}
	linksByID := map[string][]models.FeedbackIssueLink{}
	for _, l := range links {
		linksByID[l.FeedbackID] = append(linksByID[l.FeedbackID], l)
	}
	for i := range rows {
		rows[i].Groups = byTenant[rows[i].TenantID]
		rows[i].Tags = tagsByID[rows[i].ID]
		rows[i].IssueLinks = linksByID[rows[i].ID]
	}
	return nil
}
