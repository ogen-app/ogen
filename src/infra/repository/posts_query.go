package repository

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Query lists the posts matching q, oldest first, with their relations
// hydrated.
func (r *postRepository) Query(ctx context.Context, q models.PostQuery) ([]models.Post, error) {
	var posts []models.Post
	if err := postFilter(r.db.NewSelect().Model(&posts), q).OrderExpr("po.created_at ASC, po.id ASC").Scan(ctx); err != nil {
		return nil, err
	}
	if err := r.hydrateRelations(ctx, posts); err != nil {
		return nil, err
	}
	return posts, nil
}

// QueryIDs returns the ids of the first limit posts matching q, oldest first,
// and how many match in all. The total is a window over the same scan, not a
// separate Count: bun's Count skips the select hook that scopes the tenant.
// limit must be positive, since a page without rows carries no total.
func (r *postRepository) QueryIDs(ctx context.Context, q models.PostQuery, limit int) ([]string, int, error) {
	var rows []struct {
		ID    string `bun:"id"`
		Total int    `bun:"total"`
	}
	err := postFilter(r.db.NewSelect().Model((*models.Post)(nil)).Column("po.id").ColumnExpr("count(*) OVER () AS total"), q).
		OrderExpr("po.created_at ASC, po.id ASC").
		Limit(limit).
		Scan(ctx, &rows)
	if err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return []string{}, 0, nil
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids, rows[0].Total, nil
}

// isOriginal matches a post that is its set's original.
const isOriginal = "EXISTS (SELECT 1 FROM content_pieces AS cp WHERE cp.id = po.piece_id AND cp.original_post_id = po.id)"

// adaptationsFilter narrows sel by the posts' part in a set.
func adaptationsFilter(sel *bun.SelectQuery, adaptations string) *bun.SelectQuery {
	switch adaptations {
	case models.PostAdaptationsInSet:
		return sel.Where("po.piece_id IS NOT NULL")
	case models.PostAdaptationsNone:
		return sel.Where("po.piece_id IS NULL")
	case models.PostAdaptationsOriginals:
		return sel.Where(isOriginal)
	case models.PostAdaptationsAdaptations:
		return sel.Where("po.piece_id IS NOT NULL AND NOT " + isOriginal)
	}
	return sel
}

// postFilter narrows sel to the posts matching q.
func postFilter(sel *bun.SelectQuery, q models.PostQuery) *bun.SelectQuery {
	for col, f := range map[string]models.AssetValueFilter{
		"po.status": q.Status, "po.platform_id": q.Platform,
		"po.platform_post_type": q.PostType, "po.campaign_id": q.Campaign,
	} {
		if len(f.Any) > 0 {
			sel = sel.Where("? IN (?)", bun.Ident(col), bun.List(f.Any))
		}
		if len(f.Not) > 0 {
			// A post without the column set isn't one of the excluded values.
			sel = sel.Where("? IS NULL OR ? NOT IN (?)", bun.Ident(col), bun.Ident(col), bun.List(f.Not))
		}
	}
	if q.ScopeCampaign != "" {
		sel = sel.Where("po.campaign_id = ?", q.ScopeCampaign)
	}
	switch {
	case q.IDs == nil:
	case len(q.IDs) == 0:
		// None asked for is none, and IN () isn't SQL.
		sel = sel.Where("FALSE")
	default:
		sel = sel.Where("po.id IN (?)", bun.List(q.IDs))
	}
	switch q.Scheduled {
	case models.PostScheduledYes:
		sel = sel.Where("po.scheduled_at IS NOT NULL")
	case models.PostScheduledNo:
		sel = sel.Where("po.scheduled_at IS NULL")
	}
	if q.ScheduledAfter != nil {
		sel = sel.Where("po.scheduled_at >= ?", *q.ScheduledAfter)
	}
	if q.ScheduledBefore != nil {
		sel = sel.Where("po.scheduled_at < ?", *q.ScheduledBefore)
	}
	sel = adaptationsFilter(sel, q.Adaptations)
	if q.Text != "" {
		like := "%" + escapeLike(q.Text) + "%"
		sel = sel.Where(`(po.title ILIKE ? ESCAPE '\' OR po.content ILIKE ? ESCAPE '\'
			OR EXISTS (SELECT 1 FROM jsonb_array_elements(po.thread_segments) AS seg
				WHERE seg->>'content' ILIKE ? ESCAPE '\'))`, like, like, like)
	}
	return sel
}
