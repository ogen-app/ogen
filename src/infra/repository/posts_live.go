package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// LivePostRepository changes a post that is live on its network.
type LivePostRepository interface {
	// LockLive runs fn while holding the post's row lock, with the post as it
	// is stored now, provided it is still published under heldID (its Zernio
	// post) and not deleted from the network. fn changes the network and then
	// saves the named columns of current through save, so concurrent changes
	// to one post reach the network and the database in the same order, on
	// every replica. LockLive reports false, without running fn, when the
	// post is no longer live; an error from fn rolls the save back.
	LockLive(ctx context.Context, postID, heldID string, fn func(ctx context.Context, current *models.Post, save func(columns ...string) error) error) (bool, error)
}

// NewLivePostRepository returns the Bun-backed LivePostRepository.
func NewLivePostRepository(db *bun.DB) LivePostRepository {
	return &postRepository{db: db}
}

func (r *postRepository) LockLive(ctx context.Context, postID, heldID string, fn func(ctx context.Context, current *models.Post, save func(columns ...string) error) error) (bool, error) {
	live := true
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		current := new(models.Post)
		err := tx.NewSelect().Model(current).
			Where("po.id = ?", postID).
			Where("po.status = ?", models.PostStatusPublished).
			Where("po.publisher_post_id = ?", heldID).
			Where("po.unpublished_at IS NULL").
			For("UPDATE").
			Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			live = false
			return nil
		}
		if err != nil {
			return err
		}
		return fn(ctx, current, func(columns ...string) error {
			_, err := tx.NewUpdate().Model(current).Column(columns...).WherePK().Exec(ctx)
			return err
		})
	})
	if err != nil {
		return false, err
	}
	return live, nil
}
