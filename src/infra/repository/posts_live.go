package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// LiveTx is the transaction a live change runs in, holding the post's row lock.
type LiveTx interface {
	// Save writes the named columns of the post LockLive loaded.
	Save(columns ...string) error
	// AddVersion saves version with the post's next version number.
	AddVersion(version *models.PostVersion) error
}

// LivePostRepository changes a post that is live on its network.
type LivePostRepository interface {
	// LockLive runs fn while holding the post's row lock, with the post as it
	// is stored now, provided it is still published under heldID (its Zernio
	// post) and not deleted from the network. fn changes the network and
	// saves the post and its versions through tx, so concurrent changes to
	// one post reach the network and the database in the same order, on every
	// replica, and the saves commit together. LockLive reports false, without
	// running fn, when the post is no longer live; an error from fn rolls
	// every save back.
	LockLive(ctx context.Context, postID, heldID string, fn func(ctx context.Context, current *models.Post, tx LiveTx) error) (bool, error)
}

type liveTx struct {
	ctx     context.Context
	tx      bun.Tx
	current *models.Post
}

func (t liveTx) Save(columns ...string) error {
	_, err := t.tx.NewUpdate().Model(t.current).Column(columns...).WherePK().Exec(t.ctx)
	return err
}

func (t liveTx) AddVersion(version *models.PostVersion) error {
	stampCreatedBy(t.ctx, version)
	return insertNextVersion(t.ctx, t.tx, version)
}

// NewLivePostRepository returns the Bun-backed LivePostRepository.
func NewLivePostRepository(db *bun.DB) LivePostRepository {
	return &postRepository{db: db}
}

func (r *postRepository) LockLive(ctx context.Context, postID, heldID string, fn func(ctx context.Context, current *models.Post, tx LiveTx) error) (bool, error) {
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
		return fn(ctx, current, liveTx{ctx: ctx, tx: tx, current: current})
	})
	if err != nil {
		return false, err
	}
	return live, nil
}
