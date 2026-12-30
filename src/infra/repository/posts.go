package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// PostRepository defines all persistence operations for the Post domain.
type PostRepository interface {
	List(ctx context.Context) ([]models.Post, error)
	ListByCampaign(ctx context.Context, campaignID string) ([]models.Post, error)
	// Query and QueryIDs read the posts list's filter; see posts_query.go.
	Query(ctx context.Context, q models.PostQuery) ([]models.Post, error)
	QueryIDs(ctx context.Context, q models.PostQuery, limit int) ([]string, int, error)
	// ListRowsByCampaign returns the campaign's posts with only the named
	// columns set and no relations hydrated — for aggregations over a campaign.
	ListRowsByCampaign(ctx context.Context, campaignID string, columns ...string) ([]models.Post, error)
	// ListAttachTargets lists the posts that still accept attachments, for a
	// picker; see posts_attach_targets.go.
	ListAttachTargets(ctx context.Context, query string, limit int) ([]models.PostAttachTarget, error)
	// ListCampaignPostTree lists live campaigns with their posts nested, for
	// a picker; see posts_campaign_tree.go.
	ListCampaignPostTree(ctx context.Context, maxCampaigns, maxPostsPerCampaign int) ([]models.CampaignPostTree, error)
	// GetCampaignPostTree returns one campaign, archived included, with all
	// of its posts; see posts_campaign_tree.go.
	GetCampaignPostTree(ctx context.Context, id string) (*models.CampaignPostTree, error)
	Create(ctx context.Context, post *models.Post) error
	CreateBatch(ctx context.Context, posts []*models.Post) error
	GetByID(ctx context.Context, id string) (*models.Post, error)
	// GetRowByID loads the post row alone, without GetByID's campaign, platform,
	// account, asset and phase hydration — for callers that only need the
	// post's own columns.
	GetRowByID(ctx context.Context, id string) (*models.Post, error)
	// Update writes the whole record; excludeColumns drops the named columns
	// from the write so a PUT that omits the presence-aware source set
	// (used_asset_ids) doesn't clobber a concurrent membership write.
	Update(ctx context.Context, post *models.Post, excludeColumns ...string) error
	// UpdateTx is Update on db, a transaction or the pool; a nil db is the
	// pool.
	UpdateTx(ctx context.Context, db bun.IDB, post *models.Post, excludeColumns ...string) error
	// MoveDateIf sets one post's scheduled_at to to while it still has
	// status and from, on db, writing only the date and who changed it. It
	// reports whether it did. A nil db is the pool.
	MoveDateIf(ctx context.Context, db bun.IDB, postID string, status models.PostStatus, from *time.Time, to, now time.Time) (bool, error)
	// AddUsedAssetIDs / RemoveUsedAssetID are the membership write path for a
	// post's sources: they mutate only posts.used_asset_ids, in one atomic
	// UPDATE, so attaching or detaching one source never round-trips the whole
	// record and concurrent adds of different ids don't clobber each other. Both
	// return the hydrated post, or sql.ErrNoRows if it doesn't exist (in this
	// tenant). The submitted-post content-lock is enforced here too, under
	// a row lock (SELECT ... FOR UPDATE): a real source change to a submitted post
	// is refused with *PostSubmittedError even if a concurrent schedule/publish
	// wins the race against the handler's optimistic pre-check.
	AddUsedAssetIDs(ctx context.Context, id string, assetIDs []string) (*models.Post, error)
	RemoveUsedAssetID(ctx context.Context, id, assetID string) (*models.Post, error)
	// UpdateScheduledAtBatch updates only the scheduled_at (+ updated_at)
	// column of several posts atomically (CON-115 redistribution).
	UpdateScheduledAtBatch(ctx context.Context, posts []*models.Post) error
	// MoveScheduledAt moves several posts in one statement, each only while
	// it is still redistributable and its scheduled_at is still the move's
	// From. It returns the ids it moved; the others changed since and keep
	// their schedule.
	MoveScheduledAt(ctx context.Context, moves []ScheduleMove, now time.Time) ([]string, error)
	// SetScheduleIf is MoveScheduledAt on db, a transaction or the pool,
	// that may also clear a post's date: a nil To unschedules it. A nil db
	// is the pool.
	SetScheduleIf(ctx context.Context, db bun.IDB, changes []ScheduleChange, now time.Time) ([]string, error)
	// SetPostTypeIf changes several posts' post type and status, each only
	// while it still has the change's From type and status, on db. It
	// returns the ids it changed. A nil db is the pool.
	SetPostTypeIf(ctx context.Context, db bun.IDB, changes []PostTypeChange, now time.Time) ([]string, error)
	// SetVoiceIf sets a post's own brand voice while it is still the
	// change's From and the post isn't published, on db, and reports whether
	// it did. A nil db is the pool.
	SetVoiceIf(ctx context.Context, db bun.IDB, change VoiceChange, now time.Time) (bool, error)
	// UpdateSubmission is the publish workers' compare-and-set write; see
	// posts_submission.go.
	UpdateSubmission(ctx context.Context, post *models.Post, heldID string, columns ...string) (bool, error)
	// SettleFirstComment is the first-comment worker's compare-and-set write;
	// see posts_submission.go.
	SettleFirstComment(ctx context.Context, post *models.Post, columns ...string) (bool, error)
	// UpdateWhileScheduled is the same guard for a whole-record edit.
	UpdateWhileScheduled(ctx context.Context, post *models.Post, heldID string, excludeColumns ...string) (bool, error)
	// UpdateWhileScheduledTx is UpdateWhileScheduled on db; a nil db is the
	// pool.
	UpdateWhileScheduledTx(ctx context.Context, db bun.IDB, post *models.Post, heldID string, excludeColumns ...string) (bool, error)
	// ListByPublisherPostIDs projects the posts holding the given publisher
	// post ids, for the Zernio orphan sweep.
	ListByPublisherPostIDs(ctx context.Context, ids []string) ([]models.Post, error)
	Delete(ctx context.Context, id string) (bool, error)
	// DeleteTx and UnscheduleByCampaignTx run on a caller's transaction so a
	// delete commits atomically with the Zernio withdrawals it enqueues.
	DeleteTx(ctx context.Context, db bun.IDB, id string) (*models.Post, error)
	UnscheduleByCampaignTx(ctx context.Context, db bun.IDB, campaignID string) ([]models.Post, error)
	// ListScheduledByPlatform returns every post in status='scheduled'
	// for the given platform id (Sqid) — the posts that still carry a
	// live auto-publish Zernio job. CON-130 uses it to convert all of a
	// platform's upcoming auto-publish posts to manual publishing when its
	// allowlist entry is turned off. No scheduled_at filter: a scheduled
	// post that is overdue but not yet published would still auto-publish,
	// so it must be converted too.
	ListScheduledByPlatform(ctx context.Context, platformID string) ([]models.Post, error)
	// NextScheduled is the first post waiting to go out after after, in
	// campaignID when set; nil when none is.
	NextScheduled(ctx context.Context, after time.Time, campaignID string) (*models.Post, error)
	// ScheduledCounts counts the posts waiting to go out by platform,
	// account and route.
	ScheduledCounts(ctx context.Context) ([]ScheduledCount, error)
	// Reconciliation sweeper helpers.
	ListStuckScheduled(ctx context.Context, cutoff time.Time, limit int) ([]models.Post, error)
	UpdateStatusAndReason(ctx context.Context, postID string, status models.PostStatus, reason string) error
	// Build the publisher_post_id → post_id match map the
	// analytics refresh keys off. Returns id + publisher_post_id only,
	// for Zernio-published posts that actually carry a publisher post id.
	ListWithPublisherPostID(ctx context.Context) ([]models.Post, error)
	// ListSummaryProjections returns a slim projection of every post in the
	// tenant — only the columns the Campaigns-list readiness rules read,
	// with no relation hydration. One batched read serves the whole list, so
	// it needs no per-card GET /campaigns/:id/posts request.
	ListSummaryProjections(ctx context.Context) ([]models.Post, error)
	// ListManualPublishDue returns posts in status scheduled_for_manual_publishing
	// whose scheduled_at has passed (<= now), oldest-due first. Cross-tenant when
	// called under a system context (each row carries its tenant_id) — the CON-285
	// detect_manual_publish_due sweep enumerates every tenant's overdue
	// manual-publish posts in one read, then notifies per tenant. limit 0 = no cap.
	ListManualPublishDue(ctx context.Context, now time.Time, limit int) ([]models.Post, error)
	// CountPendingByAccount returns how many of the tenant's posts still
	// reference the given social account in a not-yet-published, committed-to-
	// publish state (scheduled or scheduled_for_manual_publishing). CON-133
	// disconnect uses it to guard against stranding queued posts: a non-zero
	// count blocks the disconnect with 409 unless the caller forces it.
	CountPendingByAccount(ctx context.Context, socialAccountID string) (int, error)
	// CountCreated counts every post workspace tenantID has made, the ones
	// since deleted included: the posts_total entitlement.
	CountCreated(ctx context.Context, tenantID string) (int64, error)
	// ListLinkedInWindow returns the tenant's posts on platformID that have a
	// link and are dated (scheduled or published) in [from, to), excluding
	// failed ones. Only id, cta_url, status, scheduled_at and published_at
	// are loaded.
	ListLinkedInWindow(ctx context.Context, platformID string, from, to time.Time) ([]models.Post, error)
	// PublishedAtsBetween returns the publish timestamps of the tenant's
	// Zernio-published posts in [from, to), ascending — the "posts published"
	// metric for the CON-237 overview (count + cumulative-by-day series). Kept on
	// the main DB (source of truth for what shipped), composed app-side with the
	// analytics-DB series. A non-empty platformIDs narrows to those platforms, a
	// non-empty campaignID to that campaign.
	PublishedAtsBetween(ctx context.Context, from, to time.Time, platformIDs []string, campaignID string) ([]time.Time, error)
	// ScopeKeysByID maps each of the given post ids to its platform and
	// campaign. Ids that don't resolve to a tenant post are absent from the map.
	// Lets the analytics reads, whose rows carry only a platform display name and
	// no campaign, filter by the stable ids.
	ScopeKeysByID(ctx context.Context, ids []string) (map[string]PostScopeKey, error)
	// PublishedPieceMembers returns the published posts of the given sets,
	// each set's in member order (scheduled_at, undated last, then
	// created_at), with their set's original. One query.
	PublishedPieceMembers(ctx context.Context, pieceIDs []string) ([]PieceMemberPost, error)
	// PublishedInWindow returns the tenant's posts published in [from, to),
	// each with its set and the set's original when it is in one. A
	// non-empty campaignID narrows to that campaign.
	PublishedInWindow(ctx context.Context, from, to time.Time, campaignID string) ([]PieceMemberPost, error)
	// ListPublishedSince returns the tenant's Zernio-published posts with
	// published_at >= since (zero since = all-time), ascending, WITHOUT relation
	// hydration and with only id, platform_id, platform_post_type, content,
	// media_urls and published_at set — what the lessons miner reads before
	// joining metrics app-side by post id.
	ListPublishedSince(ctx context.Context, since time.Time) ([]models.Post, error)
	// PublishedProjectionBetween returns id + platform_id + published_at for the
	// tenant's posts published in [from, to) — a zero from means unbounded-low —
	// newest first, optionally narrowed to one campaign. limit 0 = no cap. Feeds
	// the Activity daily report's "published" bucket.
	PublishedProjectionBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Post, error)
	// CreatedProjectionBetween returns id + created_by + scheduled_at + created_at
	// for the tenant's posts created in [from, to) — a zero from means
	// unbounded-low — newest first, optionally one campaign. limit 0 = no cap.
	// Feeds the Activity report's "created" bucket.
	CreatedProjectionBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Post, error)
}

type postRepository struct {
	db *bun.DB
}

// NewPostRepository returns a Bun-backed PostRepository.
func NewPostRepository(db *bun.DB) PostRepository {
	return &postRepository{db: db}
}

// PostLanguageRepository writes the two language columns of a post without
// touching the rest of the row.
type PostLanguageRepository interface {
	// SetLanguage records the language the post body is written in, only
	// while the body is still content: a body edited since it was read keeps
	// its language until it is read again. It reports whether it wrote. It is
	// not an edit, so updated_at stays.
	SetLanguage(ctx context.Context, postID, code, content string) (bool, error)
	// SetLanguageKept records the language the owner keeps although it
	// isn't the campaign's; "" clears it. It reports whether the post exists.
	SetLanguageKept(ctx context.Context, postID, code string) (bool, error)
}

// NewPostLanguageRepository returns the bun-backed PostLanguageRepository.
func NewPostLanguageRepository(db *bun.DB) PostLanguageRepository {
	return &postRepository{db: db}
}

func (r *postRepository) SetLanguage(ctx context.Context, postID, code, content string) (bool, error) {
	// The TenantScoped hook adds the tenant predicate.
	res, err := r.db.NewUpdate().
		Model((*models.Post)(nil)).
		Set("language = ?", code).
		Where("po.id = ?", postID).
		Where("po.content = ?", content).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *postRepository) SetLanguageKept(ctx context.Context, postID, code string) (bool, error) {
	res, err := r.db.NewUpdate().
		Model((*models.Post)(nil)).
		Set("language_kept = ?", code).
		Set("updated_at = ?", time.Now().UTC()).
		Where("po.id = ?", postID).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *postRepository) ListPublishedSince(ctx context.Context, since time.Time) ([]models.Post, error) {
	var posts []models.Post
	q := r.db.NewSelect().Model(&posts).
		Column("po.id", "po.platform_id", "po.platform_post_type", "po.content", "po.media_urls", "po.published_at").
		Where("po.publisher = ?", "zernio").
		Where("po.published_at IS NOT NULL").
		OrderExpr("po.published_at ASC")
	if !since.IsZero() {
		q = q.Where("po.published_at >= ?", since)
	}
	// Only the columns the lessons miner reads, and no hydrateRelations: an
	// all-time read must not drag every published post's results, thread
	// segments and notes along.
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return posts, nil
}

// PostScopeKey is what the analytics reads narrow a post by.
type PostScopeKey struct {
	PlatformID string
	CampaignID string
}

// PieceMemberPost is a published post of a set, with what the analytics reads
// need of it and of its set's original.
type PieceMemberPost struct {
	ID              string     `bun:"id"`
	PieceID         string     `bun:"piece_id"`
	CampaignID      string     `bun:"campaign_id"`
	PlatformID      string     `bun:"platform_id"`
	SocialAccountID string     `bun:"social_account_id"`
	Title           string     `bun:"title"`
	PublishedAt     *time.Time `bun:"published_at"`
	PublisherPostID string     `bun:"publisher_post_id"`
	// OriginalPostID, OriginalTitle and OriginalPublishedAt are the set's
	// original's, published or not.
	OriginalPostID      string     `bun:"original_post_id"`
	OriginalTitle       string     `bun:"original_title"`
	OriginalPublishedAt *time.Time `bun:"original_published_at"`
}

func (r *postRepository) PublishedPieceMembers(ctx context.Context, pieceIDs []string) ([]PieceMemberPost, error) {
	if len(pieceIDs) == 0 {
		return nil, nil
	}
	var rows []PieceMemberPost
	// The model's hook scopes po to the tenant; the joins match it.
	err := pieceMemberSelect(r.db, "JOIN").
		Where("po.piece_id IN (?)", bun.List(pieceIDs)).
		Where("po.status = ?", models.PostStatusPublished).
		OrderExpr("po.piece_id, po.scheduled_at ASC NULLS LAST, po.created_at ASC, po.id ASC").
		Scan(ctx, &rows)
	return rows, err
}

func (r *postRepository) PublishedInWindow(ctx context.Context, from, to time.Time, campaignID string) ([]PieceMemberPost, error) {
	var rows []PieceMemberPost
	q := pieceMemberSelect(r.db, "LEFT JOIN").
		Where("po.status = ?", models.PostStatusPublished).
		Where("po.published_at >= ? AND po.published_at < ?", from, to).
		OrderExpr("po.published_at, po.id")
	if campaignID != "" {
		q = q.Where("po.campaign_id = ?", campaignID)
	}
	err := q.Scan(ctx, &rows)
	return rows, err
}

// pieceMemberSelect reads PieceMemberPost rows, joining the set and its
// original with join (JOIN for members only, LEFT JOIN for any post). The
// model's hook scopes po to the tenant; the joins match it.
func pieceMemberSelect(db bun.IDB, join string) *bun.SelectQuery {
	return db.NewSelect().Model((*models.Post)(nil)).
		ColumnExpr("po.id, COALESCE(po.piece_id, '') AS piece_id, po.campaign_id, COALESCE(po.platform_id, '') AS platform_id").
		ColumnExpr("COALESCE(po.social_account_id, '') AS social_account_id, COALESCE(po.title, '') AS title, po.published_at").
		ColumnExpr("COALESCE(po.publisher_post_id, '') AS publisher_post_id").
		ColumnExpr("COALESCE(pc.original_post_id, '') AS original_post_id, COALESCE(o.title, '') AS original_title, o.published_at AS original_published_at").
		Join(join + " content_pieces AS pc ON pc.id = po.piece_id AND pc.tenant_id = po.tenant_id").
		Join(join + " posts AS o ON o.id = pc.original_post_id AND o.tenant_id = po.tenant_id")
}

func (r *postRepository) PublishedAtsBetween(ctx context.Context, from, to time.Time, platformIDs []string, campaignID string) ([]time.Time, error) {
	var ats []time.Time
	// BeforeSelect adds the tenant predicate. published_at IS NOT NULL is implied
	// by the range bounds (NULL compares false), but stated for clarity.
	q := r.db.NewSelect().Model((*models.Post)(nil)).
		Column("published_at").
		Where("po.publisher = ?", "zernio").
		Where("po.published_at >= ?", from).
		Where("po.published_at < ?", to).
		OrderExpr("po.published_at ASC")
	if len(platformIDs) > 0 {
		q = q.Where("po.platform_id IN (?)", bun.List(platformIDs))
	}
	if campaignID != "" {
		q = q.Where("po.campaign_id = ?", campaignID)
	}
	if err := q.Scan(ctx, &ats); err != nil {
		return nil, err
	}
	return ats, nil
}

func (r *postRepository) ScopeKeysByID(ctx context.Context, ids []string) (map[string]PostScopeKey, error) {
	out := make(map[string]PostScopeKey, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	var rows []models.Post
	if err := r.db.NewSelect().Model(&rows).
		Column("id", "platform_id", "campaign_id").
		Where("po.id IN (?)", bun.List(ids)).
		Scan(ctx); err != nil {
		return nil, err
	}
	for _, p := range rows {
		out[p.ID] = PostScopeKey{PlatformID: p.PlatformID, CampaignID: p.CampaignID}
	}
	return out, nil
}

func (r *postRepository) ListManualPublishDue(ctx context.Context, now time.Time, limit int) ([]models.Post, error) {
	var posts []models.Post
	q := r.db.NewSelect().Model(&posts).
		Column("id", "tenant_id", "campaign_id", "platform_id", "created_by", "scheduled_at").
		Where("po.status = ?", string(models.PostStatusScheduledForManualPublish)).
		Where("po.scheduled_at IS NOT NULL").
		Where("po.scheduled_at <= ?", now).
		OrderExpr("po.scheduled_at ASC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) PublishedProjectionBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Post, error) {
	var posts []models.Post
	q := r.db.NewSelect().Model(&posts).
		Column("id", "platform_id", "published_at").
		Where("po.published_at IS NOT NULL").
		Where("po.published_at < ?", to)
	if !from.IsZero() {
		q = q.Where("po.published_at >= ?", from)
	}
	if campaignID != "" {
		q = q.Where("po.campaign_id = ?", campaignID)
	}
	q = q.OrderExpr("po.published_at DESC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) CreatedProjectionBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Post, error) {
	var posts []models.Post
	q := r.db.NewSelect().Model(&posts).
		Column("id", "created_by", "scheduled_at", "created_at").
		Where("po.created_at < ?", to)
	if !from.IsZero() {
		q = q.Where("po.created_at >= ?", from)
	}
	if campaignID != "" {
		q = q.Where("po.campaign_id = ?", campaignID)
	}
	q = q.OrderExpr("po.created_at DESC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) List(ctx context.Context) ([]models.Post, error) {
	var posts []models.Post
	if err := r.db.NewSelect().Model(&posts).OrderExpr("created_at ASC").Scan(ctx); err != nil {
		return nil, err
	}
	if err := r.hydrateRelations(ctx, posts); err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) ListByCampaign(ctx context.Context, campaignID string) ([]models.Post, error) {
	var posts []models.Post
	if err := r.db.NewSelect().Model(&posts).Where("po.campaign_id = ?", campaignID).OrderExpr("created_at ASC").Scan(ctx); err != nil {
		return nil, err
	}
	if err := r.hydrateRelations(ctx, posts); err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) ListRowsByCampaign(ctx context.Context, campaignID string, columns ...string) ([]models.Post, error) {
	var posts []models.Post
	err := r.db.NewSelect().Model(&posts).
		Column(columns...).
		Where("po.campaign_id = ?", campaignID).
		OrderExpr("po.created_at ASC").
		Scan(ctx)
	return posts, err
}

func (r *postRepository) Create(ctx context.Context, post *models.Post) error {
	_, err := r.db.NewInsert().Model(post).Exec(ctx)
	return err
}

func (r *postRepository) CreateBatch(ctx context.Context, posts []*models.Post) error {
	if len(posts) == 0 {
		return nil
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(&posts).Exec(ctx)
		return err
	})
}

func (r *postRepository) GetByID(ctx context.Context, id string) (*models.Post, error) {
	post, err := r.GetRowByID(ctx, id)
	if err != nil {
		return nil, err
	}
	posts := []models.Post{*post}
	if err := r.hydrateRelations(ctx, posts); err != nil {
		return nil, err
	}
	return &posts[0], nil
}

func (r *postRepository) GetRowByID(ctx context.Context, id string) (*models.Post, error) {
	post := new(models.Post)
	if err := r.db.NewSelect().Model(post).Where("po.id = ?", id).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	return post, nil
}

// Update writes the whole post record. excludeColumns drops the named columns
// from the UPDATE: the CON-233 source set (used_asset_ids) has its own atomic
// membership write path, so a whole-record PUT that omits it must leave the
// stored value untouched at the DB — not restate the hydrated (pre-read) value,
// which would clobber a concurrent AddUsedAssetIDs/RemoveUsedAssetID that landed
// after the caller's GetByID. The set columns (models.PostMembershipColumns)
// are always left out, for the same reason.
func (r *postRepository) Update(ctx context.Context, post *models.Post, excludeColumns ...string) error {
	return r.UpdateTx(ctx, nil, post, excludeColumns...)
}

func (r *postRepository) UpdateTx(ctx context.Context, db bun.IDB, post *models.Post, excludeColumns ...string) error {
	if db == nil {
		db = r.db
	}
	post.MarkEdited(ctx)
	_, err := db.NewUpdate().Model(post).WherePK().
		ExcludeColumn(wholeRowExcludes(excludeColumns)...).
		Exec(ctx)
	return err
}

// wholeRowExcludes is excludeColumns plus the set columns, which a whole-row
// post write never restates.
func wholeRowExcludes(excludeColumns []string) []string {
	return slices.Concat(models.PostMembershipColumns, excludeColumns)
}

// PostSubmittedError reports that a CON-233 source-membership write was refused
// because the post is in a submitted state (scheduled/published) and its sources
// are frozen. The membership repo methods verify the status and apply
// the write atomically under a row lock, so a concurrent schedule/publish that
// slips in after a handler's optimistic pre-check is still caught here and
// surfaced as a lock (HTTP 409) rather than silently mutating a frozen post. The
// carried Status feeds the handler's 409 message.
type PostSubmittedError struct {
	Status models.PostStatus
}

func (e *PostSubmittedError) Error() string {
	return "post is submitted (" + string(e.Status) + "); its sources are locked"
}

// AddUsedAssetIDs unions assetIDs into posts.used_asset_ids atomically,
// mirroring campaignRepository.AddAssetIDs. An empty input is a no-op read that
// still validates existence. The TenantScoped hook scopes the UPDATE, so an
// unknown or foreign id surfaces as sql.ErrNoRows. A real change to a submitted
// post is refused with *PostSubmittedError; see mutateUsedAssets.
func (r *postRepository) AddUsedAssetIDs(ctx context.Context, id string, assetIDs []string) (*models.Post, error) {
	if len(assetIDs) == 0 {
		return r.GetByID(ctx, id)
	}
	payload, err := json.Marshal(assetIDs)
	if err != nil {
		return nil, err
	}
	// A union adds nothing (no real change) only when every incoming id is
	// already present.
	changes := func(current models.StringSlice) bool {
		for _, a := range assetIDs {
			if !slices.Contains(current, a) {
				return true
			}
		}
		return false
	}
	if err := r.mutateUsedAssets(ctx, id, jsonbIDUnionSet("used_asset_ids"), string(payload), changes); err != nil {
		return nil, err
	}
	return r.GetByID(ctx, id)
}

// RemoveUsedAssetID drops assetID from posts.used_asset_ids atomically.
// Removal is idempotent — an absent id still matches the row and changes nothing.
// A real change to a submitted post is refused with *PostSubmittedError;
// see mutateUsedAssets.
func (r *postRepository) RemoveUsedAssetID(ctx context.Context, id, assetID string) (*models.Post, error) {
	changes := func(current models.StringSlice) bool {
		return slices.Contains(current, assetID)
	}
	if err := r.mutateUsedAssets(ctx, id, jsonbIDRemoveSet("used_asset_ids"), assetID, changes); err != nil {
		return nil, err
	}
	return r.GetByID(ctx, id)
}

// mutateUsedAssets applies one used_asset_ids write (setExpr/arg) atomically with
// the CON-251 content-lock. It locks the row FOR UPDATE, so the submitted-state
// check and the write cannot straddle a concurrent schedule/publish: if the
// change would really alter the set (changes reports true) on a submitted post,
// it refuses with *PostSubmittedError instead of writing. A no-op is allowed on
// any status (matching the handler's no-op rule); an unknown or foreign id
// surfaces as sql.ErrNoRows.
func (r *postRepository) mutateUsedAssets(ctx context.Context, id, setExpr string, arg any, changes func(current models.StringSlice) bool) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		current := new(models.Post)
		err := tx.NewSelect().Model(current).
			Column("id", "status", "used_asset_ids").
			Where("po.id = ?", id).
			For("UPDATE").
			Scan(ctx)
		if err != nil {
			return err // sql.ErrNoRows when missing or in another tenant
		}
		changed := changes(current.UsedAssetIDs)
		if changed && current.Status.IsSubmitted() {
			return &PostSubmittedError{Status: current.Status}
		}
		q := tx.NewUpdate().
			Model((*models.Post)(nil)).
			Set(setExpr, arg).
			Set("updated_at = ?", time.Now().UTC())
		// A write that changes no source leaves the last editor as it was.
		if changed {
			q = setEditor(ctx, q)
		}
		res, err := q.Where("po.id = ?", id).Exec(ctx)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
}

func (r *postRepository) CountPendingByAccount(ctx context.Context, socialAccountID string) (int, error) {
	// BeforeSelect adds the tenant predicate; the status filter is the set of
	// states that would still attempt to publish against this account. draft /
	// ready_for_publish are excluded — they're freely editable, not committed.
	return CountRows(ctx, r.db.NewSelect().Model((*models.Post)(nil)).
		Where("po.social_account_id = ?", socialAccountID).
		Where("po.status IN (?)", bun.List([]models.PostStatus{
			models.PostStatusScheduled,
			models.PostStatusScheduledForManualPublish,
		})))
}

func (r *postRepository) CountCreated(ctx context.Context, tenantID string) (int64, error) {
	// A raw query runs no model hook, so the tenant is filtered explicitly.
	// A delete removes the post's row; tenant_post_counts keeps how many went.
	var n int64
	err := r.db.NewRaw(`SELECT (SELECT count(*) FROM posts WHERE tenant_id = ?)
		+ COALESCE((SELECT deleted FROM tenant_post_counts WHERE tenant_id = ?), 0)`, tenantID, tenantID).
		Scan(ctx, &n)
	return n, err
}

func (r *postRepository) ListLinkedInWindow(ctx context.Context, platformID string, from, to time.Time) ([]models.Post, error) {
	var out []models.Post
	err := r.db.NewSelect().Model(&out).
		Column("po.id", "po.cta_url", "po.status", "po.scheduled_at", "po.published_at").
		Where("po.platform_id = ?", platformID).
		Where("po.cta_url <> ''").
		Where("po.status <> ?", models.PostStatusFailed).
		Where("COALESCE(po.published_at, po.scheduled_at) >= ?", from).
		Where("COALESCE(po.published_at, po.scheduled_at) < ?", to).
		Scan(ctx)
	return out, err
}

func (r *postRepository) UpdateScheduledAtBatch(ctx context.Context, posts []*models.Post) error {
	if len(posts) == 0 {
		return nil
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// One UPDATE … FROM (VALUES …) writes every post's schedule columns;
		// the TenantScoped hook adds the tenant predicate. The status guard
		// limits the write to still-eligible posts, so a post that was
		// concurrently published, scheduled, or already redistributed matches
		// no row, and the row-count check fails the whole transaction rather
		// than clobbering a schedule that moved out from under us.
		values := tx.NewValues(&posts).Column("id", "scheduled_at", "updated_at")
		res, err := setEditor(ctx, tx.NewUpdate().
			With("_data", values).
			Model((*models.Post)(nil)).
			TableExpr("_data").
			Set("scheduled_at = _data.scheduled_at").
			Set("updated_at = _data.updated_at")).
			Where("po.id = _data.id").
			Where("po.status IN (?)", bun.List([]models.PostStatus{
				models.PostStatusPlanned, models.PostStatusDraft, models.PostStatusReadyForPublish,
			})).
			Exec(ctx)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if int(n) != len(posts) {
			return fmt.Errorf("%d of %d posts are no longer eligible for redistribution (status changed or removed)", len(posts)-int(n), len(posts))
		}
		return nil
	})
}

// ScheduleMove is one post's move: from the scheduled_at it had when the
// move was planned (nil for an undated post) to its new one.
type ScheduleMove struct {
	PostID string
	From   *time.Time
	To     time.Time
}

// scheduleMoveRow is a ScheduleMove as a VALUES row.
type scheduleMoveRow struct {
	ID     string     `bun:"id"`
	FromAt *time.Time `bun:"from_at,type:timestamptz"`
	ToAt   time.Time  `bun:"to_at,type:timestamptz"`
}

func (r *postRepository) MoveScheduledAt(ctx context.Context, moves []ScheduleMove, now time.Time) ([]string, error) {
	moved := []string{}
	if len(moves) == 0 {
		return moved, nil
	}
	rows := make([]scheduleMoveRow, len(moves))
	for i, m := range moves {
		rows[i] = scheduleMoveRow{ID: m.PostID, FromAt: m.From, ToAt: m.To}
	}
	// The TenantScoped hook adds the tenant predicate; the status and
	// scheduled_at guards skip a post scheduled, published or moved since.
	_, err := setEditor(ctx, r.db.NewUpdate().
		With("_data", r.db.NewValues(&rows)).
		Model((*models.Post)(nil)).
		TableExpr("_data").
		Set("scheduled_at = _data.to_at").
		Set("updated_at = ?", now)).
		Where("po.id = _data.id").
		Where("po.scheduled_at IS NOT DISTINCT FROM _data.from_at").
		Where("po.status IN (?)", bun.List([]models.PostStatus{
			models.PostStatusPlanned, models.PostStatusDraft, models.PostStatusReadyForPublish,
		})).
		Returning("po.id").
		Exec(ctx, &moved)
	return moved, err
}

// Delete hard-deletes the post with its assistant thread, in one
// transaction.
func (r *postRepository) Delete(ctx context.Context, id string) (bool, error) {
	var deleted *models.Post
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		deleted, err = r.DeleteTx(ctx, tx, id)
		return err
	})
	return deleted != nil, err
}

// ListStuckScheduled returns Posts in status='scheduled' whose
// scheduled_at is older than cutoff, capped at limit. Used by the
// reconciliation sweeper. NULL scheduled_at rows are
// skipped — a Scheduled post without a scheduled_at is a data
// integrity bug, not a reconciliation candidate.
func (r *postRepository) ListStuckScheduled(ctx context.Context, cutoff time.Time, limit int) ([]models.Post, error) {
	if limit <= 0 {
		limit = 100
	}
	var posts []models.Post
	err := r.db.NewSelect().
		Model(&posts).
		// Only sweep posts owned by active tenants: a suspended or
		// deleted tenant's scheduled posts are left untouched, not forced Failed.
		Join("JOIN tenants AS t ON t.id = po.tenant_id").
		Where("t.status = ?", models.TenantStatusActive).
		Where("po.status = ?", models.PostStatusScheduled).
		Where("po.scheduled_at IS NOT NULL").
		Where("po.scheduled_at < ?", cutoff).
		OrderExpr("po.scheduled_at ASC").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return posts, nil
}

// ListScheduledByPlatform returns the tenant's posts in
// status='scheduled' for platformID (a platform Sqid), oldest
// scheduled_at first. See the interface doc for why scheduled_at is not
// filtered.
func (r *postRepository) ListScheduledByPlatform(ctx context.Context, platformID string) ([]models.Post, error) {
	var posts []models.Post
	err := r.db.NewSelect().
		Model(&posts).
		Where("po.status = ?", models.PostStatusScheduled).
		Where("po.platform_id = ?", platformID).
		OrderExpr("po.scheduled_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return posts, nil
}

// UpdateStatusAndReason atomically sets status + failure_reason on
// one Post. Used by the reconciliation sweeper to avoid loading the
// full row just to flip two fields.
func (r *postRepository) UpdateStatusAndReason(ctx context.Context, postID string, status models.PostStatus, reason string) error {
	_, err := r.db.NewUpdate().
		Model((*models.Post)(nil)).
		Set("status = ?", status).
		Set("failure_reason = ?", reason).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", postID).
		Exec(ctx)
	return err
}

// ListWithPublisherPostID returns the (id, publisher_post_id) projection
// for every post that carries the Zernio publisher marker and a non-empty
// publisher_post_id — i.e. that was submitted through Zernio, whatever its
// current Ogen status. Status is deliberately NOT filtered: a partial
// publish maps to Ogen `failed` (see poll_zernio_status) yet still has real
// per-platform analytics that CON-93 §10 requires us to surface, and
// Zernio's own source=late filter is what gates which posts actually have
// analytics. The analytics refresh queue turns this into a
// publisher_post_id → post_id map to match the batch Zernio returns back to
// local posts. No relation hydration — only the two columns
// are needed.
func (r *postRepository) ListWithPublisherPostID(ctx context.Context) ([]models.Post, error) {
	var posts []models.Post
	err := r.db.NewSelect().
		Model(&posts).
		// title / published_at / platform_id / publisher are denormalised onto
		// the analytics snapshot at refresh time (CON-125 Track B), so the
		// overview read needs no cross-DB join back to posts/platforms.
		Column("id", "tenant_id", "publisher_post_id", "title", "published_at", "platform_id", "publisher").
		// Only refresh analytics for active tenants: a suspended or
		// deleted tenant's posts are excluded from the cross-tenant sweep.
		Join("JOIN tenants AS t ON t.id = po.tenant_id").
		Where("t.status = ?", models.TenantStatusActive).
		Where("po.publisher = ?", models.PublisherZernio).
		Where("po.publisher_post_id IS NOT NULL").
		Where("po.publisher_post_id <> ''").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return posts, nil
}

// ListSummaryProjections returns a lightweight projection of every post in the
// caller's tenant — only the columns lib/campaignReadiness reads to score a
// campaign on the Campaigns list: status + schedule/publish times +
// platform, post-type, and phase ids + media presence. It deliberately skips
// relation hydration and the heavy title/content columns, so one batched read
// replaces the N per-card GET /campaigns/:id/posts requests without shipping
// Markdown bodies or hydrated campaign/platform/asset graphs.
//
// Rows are ordered by campaign so the caller groups them in a single pass.
// Tenant scoping is applied by the TenantScoped BeforeSelect hook on
// models.Post — hence the real model rather than a bespoke struct, which would
// bypass the hook and leak across tenants.
func (r *postRepository) ListSummaryProjections(ctx context.Context) ([]models.Post, error) {
	var posts []models.Post
	err := r.db.NewSelect().
		Model(&posts).
		Column("id", "campaign_id", "status", "scheduled_at", "published_at",
			"platform_id", "platform_post_type", "campaign_type_phase_id",
			"media_urls", "created_by", "failure_reason", "created_at", "updated_at").
		OrderExpr("campaign_id ASC, created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return posts, nil
}

func (r *postRepository) hydrateRelations(ctx context.Context, posts []models.Post) error {
	for i := range posts {
		posts[i].UsedAssets = []models.Asset{}
	}

	campaignIDs := collectIDs(posts, func(p models.Post) string { return p.CampaignID })
	platformIDs := collectIDs(posts, func(p models.Post) string { return p.PlatformID })
	socialAccountIDs := collectIDs(posts, func(p models.Post) string { return p.SocialAccountID })
	assetIDs := collectIDsFlat(posts, func(p models.Post) []string { return p.UsedAssetIDs })
	phaseIDs := collectIDsPtr(posts, func(p models.Post) *string { return p.CampaignTypePhaseID })

	campaignByID, err := fetchByIDs[models.Campaign](ctx, r.db, campaignIDs, func(c *models.Campaign) string { return c.ID })
	if err != nil {
		return err
	}
	for _, c := range campaignByID {
		c.Tags = []models.Tag{}
	}

	platformByID, err := fetchByIDs[models.Platform](ctx, r.db, platformIDs, func(p *models.Platform) string { return p.ID })
	if err != nil {
		return err
	}

	// Hydrate the chosen same-platform account. Soft-deleted
	// (disconnected) rows are still fetched so the UI can show which
	// account a historical post targeted.
	socialAccountByID, err := fetchByIDs[models.SocialAccount](ctx, r.db, socialAccountIDs, func(a *models.SocialAccount) string { return a.ID })
	if err != nil {
		return err
	}

	// A post names its source assets; their full text (transcripts, scraped
	// pages) is not part of the post and is left unread.
	assetByID, err := fetchByIDs[models.Asset](ctx, r.db, assetIDs, func(p *models.Asset) string { return p.ID }, "content")
	if err != nil {
		return err
	}
	for _, p := range assetByID {
		p.Tags = []models.Tag{}
	}

	phaseByID, err := fetchByIDs[models.CampaignTypePhase](ctx, r.db, phaseIDs, func(p *models.CampaignTypePhase) string { return p.ID })
	if err != nil {
		return err
	}

	ideaCounts, err := r.ideaCounts(ctx, collectIDs(posts, func(p models.Post) string { return p.ID }))
	if err != nil {
		return err
	}

	pieces, err := r.pieceSummaries(ctx, posts)
	if err != nil {
		return err
	}

	for i, p := range posts {
		posts[i].Campaign = campaignByID[p.CampaignID]
		posts[i].Platform = platformByID[p.PlatformID]
		posts[i].SocialAccount = socialAccountByID[p.SocialAccountID]
		for _, id := range p.UsedAssetIDs {
			if asset, ok := assetByID[id]; ok {
				posts[i].UsedAssets = append(posts[i].UsedAssets, *asset)
			}
		}
		if p.CampaignTypePhaseID != nil {
			posts[i].CampaignTypePhase = phaseByID[*p.CampaignTypePhaseID]
		}
		posts[i].IdeaCount = ideaCounts[p.ID]
		if pr := pieces[p.ID]; pr != nil {
			posts[i].Piece = pr.summary
			posts[i].BehindOriginal = pr.originalChangedAt != nil
			posts[i].OriginalChangedAt = pr.originalChangedAt
		}
	}
	return nil
}

// ideaCounts is how many ideas each of postIDs was made from; posts made
// from none are absent.
func (r *postRepository) ideaCounts(ctx context.Context, postIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(postIDs) == 0 {
		return out, nil
	}
	var rows []struct {
		PostID string `bun:"post_id"`
		N      int    `bun:"n"`
	}
	err := r.db.NewSelect().Model((*models.PostIdea)(nil)).
		ColumnExpr("pi.post_id, count(*) AS n").
		Where("pi.post_id IN (?)", bun.List(postIDs)).
		GroupExpr("pi.post_id").
		Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("count posts' ideas: %w", err)
	}
	for _, row := range rows {
		out[row.PostID] = row.N
	}
	return out, nil
}
