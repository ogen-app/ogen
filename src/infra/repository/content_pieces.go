package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ConstraintPieceSameCampaign is raised by the trigger that refuses moving a
// post in a set to another campaign before it leaves the set.
const ConstraintPieceSameCampaign = "posts_piece_same_campaign"

// PieceRepository reads sets: an original post and its adaptations.
type PieceRepository interface {
	// GetByID returns the set row, or sql.ErrNoRows when it doesn't exist in
	// this tenant.
	GetByID(ctx context.Context, id string) (*models.ContentPiece, error)
	// MemberIDs returns the ids of the set's posts in member order; none
	// when the set doesn't exist in this tenant.
	MemberIDs(ctx context.Context, pieceID string) ([]string, error)
}

type pieceRepository struct {
	db *bun.DB
}

// NewPieceRepository returns a PieceRepository over db.
func NewPieceRepository(db *bun.DB) PieceRepository {
	return &pieceRepository{db: db}
}

func (r *pieceRepository) GetByID(ctx context.Context, id string) (*models.ContentPiece, error) {
	piece := new(models.ContentPiece)
	if err := r.db.NewSelect().Model(piece).Where("pc.id = ?", id).Scan(ctx); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	return piece, nil
}

func (r *pieceRepository) MemberIDs(ctx context.Context, pieceID string) ([]string, error) {
	members, err := pieceMembers(ctx, r.db, []string{pieceID})
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(members[pieceID]))
	for _, m := range members[pieceID] {
		ids = append(ids, m.PostID)
	}
	return ids, nil
}

// pieceMemberRow is one member post of a set, with the set's original.
type pieceMemberRow struct {
	PieceID        string `bun:"piece_id"`
	OriginalPostID string `bun:"original_post_id"`
	// Behind reports that the post is behind the original (see
	// models.Post.BehindOriginal); OriginalChangedAt is when the original's
	// text last changed.
	Behind            bool              `bun:"behind"`
	OriginalChangedAt time.Time         `bun:"original_changed_at"`
	PostID            string            `bun:"id"`
	PlatformID        string            `bun:"platform_id"`
	SocialAccountID   string            `bun:"social_account_id"`
	PostType          string            `bun:"platform_post_type"`
	Status            models.PostStatus `bun:"status"`
	ScheduledAt       *time.Time        `bun:"scheduled_at"`
}

// pieceMembers returns the members of each of pieceIDs in member order:
// scheduled first by date, then unscheduled, each by creation. One query
// serves them all. The set's writes keep every set in one campaign with two
// or more posts, so every member counts.
func pieceMembers(ctx context.Context, db bun.IDB, pieceIDs []string) (map[string][]pieceMemberRow, error) {
	out := map[string][]pieceMemberRow{}
	if len(pieceIDs) == 0 {
		return out, nil
	}
	var rows []pieceMemberRow
	// An adaptation is behind when it isn't published and the version of
	// the original it was made from no longer holds the original's text. A
	// post with no version, or one of another post, is not tracked.
	err := db.NewSelect().Model((*models.Post)(nil)).
		ColumnExpr("po.piece_id, pc.original_post_id, po.id, po.platform_id, po.social_account_id, po.platform_post_type, po.status, po.scheduled_at").
		ColumnExpr(`(po.id <> o.id AND po.status <> ? AND v.id IS NOT NULL AND v.content IS DISTINCT FROM o.content) AS behind`, models.PostStatusPublished).
		ColumnExpr("o.content_changed_at AS original_changed_at").
		Join("JOIN content_pieces AS pc ON pc.id = po.piece_id AND pc.tenant_id = po.tenant_id").
		Join("JOIN posts AS o ON o.id = pc.original_post_id AND o.tenant_id = po.tenant_id").
		Join("LEFT JOIN post_versions AS v ON v.id = po.adapted_from_version_id AND v.post_id = o.id AND v.tenant_id = po.tenant_id").
		Where("po.piece_id IN (?)", bun.List(pieceIDs)).
		OrderExpr("po.scheduled_at ASC NULLS LAST, po.created_at ASC, po.id ASC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.PieceID] = append(out[row.PieceID], row)
	}
	return out, nil
}
