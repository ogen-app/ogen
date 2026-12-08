package repository

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// LivePostRepository writes a post that is live on its network.
type LivePostRepository interface {
	// UpdateLive writes the named columns of post only while it is still
	// published under heldID, its Zernio post, and not deleted from the
	// network. It reports false when the post moved on in between.
	UpdateLive(ctx context.Context, post *models.Post, heldID string, columns ...string) (bool, error)
}

// NewLivePostRepository returns the Bun-backed LivePostRepository.
func NewLivePostRepository(db *bun.DB) LivePostRepository {
	return &postRepository{db: db}
}

func (r *postRepository) UpdateLive(ctx context.Context, post *models.Post, heldID string, columns ...string) (bool, error) {
	res, err := r.db.NewUpdate().Model(post).
		Column(columns...).
		Where("status = ?", models.PostStatusPublished).
		Where("publisher_post_id = ?", heldID).
		Where("unpublished_at IS NULL").
		WherePK().
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
