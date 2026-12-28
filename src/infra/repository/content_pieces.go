package repository

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// PieceRepository reads sets: an original post and its adaptations.
type PieceRepository interface {
	// GetByID returns the set row, or sql.ErrNoRows when it doesn't exist in
	// this tenant.
	GetByID(ctx context.Context, id string) (*models.ContentPiece, error)
	// MemberIDs returns the ids of the set's posts in member order. It is
	// empty when the set shows as none (see pieceMembers).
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
	PieceID         string            `bun:"piece_id"`
	OriginalPostID  string            `bun:"original_post_id"`
	PostID          string            `bun:"id"`
	PlatformID      string            `bun:"platform_id"`
	SocialAccountID string            `bun:"social_account_id"`
	PostType        string            `bun:"platform_post_type"`
	Status          models.PostStatus `bun:"status"`
	ScheduledAt     *time.Time        `bun:"scheduled_at"`
}

// pieceMembers returns the members of each of pieceIDs in member order:
// scheduled first by date, then unscheduled, each by creation. One query
// serves them all.
//
// A member is a post in the set's own campaign, so a post moved to another
// campaign is in no set. A set with fewer than two members, or whose original
// moved campaign, is absent, as if it didn't exist: these are what deleting a
// member or moving a post leave until the set is mended.
func pieceMembers(ctx context.Context, db bun.IDB, pieceIDs []string) (map[string][]pieceMemberRow, error) {
	out := map[string][]pieceMemberRow{}
	if len(pieceIDs) == 0 {
		return out, nil
	}
	var rows []pieceMemberRow
	err := db.NewSelect().Model((*models.Post)(nil)).
		ColumnExpr("po.piece_id, pc.original_post_id, po.id, po.platform_id, po.social_account_id, po.platform_post_type, po.status, po.scheduled_at").
		Join("JOIN content_pieces AS pc ON pc.id = po.piece_id AND pc.tenant_id = po.tenant_id AND pc.campaign_id = po.campaign_id").
		Where("po.piece_id IN (?)", bun.List(pieceIDs)).
		OrderExpr("po.scheduled_at ASC NULLS LAST, po.created_at ASC, po.id ASC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.PieceID] = append(out[row.PieceID], row)
	}
	maps.DeleteFunc(out, func(_ string, members []pieceMemberRow) bool {
		return len(members) < 2 || !slices.ContainsFunc(members, func(m pieceMemberRow) bool { return m.PostID == m.OriginalPostID })
	})
	return out, nil
}
