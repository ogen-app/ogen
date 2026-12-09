package repository

import (
	"context"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// SocialAccountBoardRepository keeps Ogen's copy of each Pinterest account's
// boards (see models.SocialAccountBoard).
type SocialAccountBoardRepository interface {
	// List returns an account's boards, most recently used first, then by name.
	List(ctx context.Context, accountID string) ([]models.SocialAccountBoard, error)

	// Get returns one board, or sql.ErrNoRows.
	Get(ctx context.Context, accountID, boardID string) (*models.SocialAccountBoard, error)

	// Replace makes the account's boards exactly boards: new ones are added,
	// existing ones updated, and the ones missing from the list deleted. A
	// board keeps its is_default and last_used_at.
	Replace(ctx context.Context, accountID string, boards []models.SocialAccountBoard, now time.Time) error

	// Upsert adds or updates one board, keeping its is_default and
	// last_used_at. A zero RefreshedAt stores the board as unlisted (seen
	// outside a full listing), which leaves the list stale.
	Upsert(ctx context.Context, b models.SocialAccountBoard) error

	// WithAccountLock runs fn while holding a lock on the account's boards,
	// across server instances, so changes made on Zernio and here keep one
	// order. fn gets a repository on the lock's own transaction: writes
	// through it need no second connection while the lock is held.
	WithAccountLock(ctx context.Context, accountID string, fn func(context.Context, SocialAccountBoardRepository) error) error

	// SetDefault makes boardID the account's only default board. Returns
	// false when the board isn't stored.
	SetDefault(ctx context.Context, accountID, boardID string) (bool, error)

	// TouchUsed records that a post was published to the board.
	TouchUsed(ctx context.Context, accountID, boardID string, at time.Time) error
}

type socialAccountBoardRepository struct {
	db bun.IDB
}

func NewSocialAccountBoardRepository(db *bun.DB) SocialAccountBoardRepository {
	return &socialAccountBoardRepository{db: db}
}

func (r *socialAccountBoardRepository) List(ctx context.Context, accountID string) ([]models.SocialAccountBoard, error) {
	var out []models.SocialAccountBoard
	if err := r.db.NewSelect().Model(&out).
		Where("sab.social_account_id = ?", accountID).
		OrderExpr("sab.last_used_at DESC NULLS LAST, lower(sab.name) ASC").
		Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *socialAccountBoardRepository) Get(ctx context.Context, accountID, boardID string) (*models.SocialAccountBoard, error) {
	b := new(models.SocialAccountBoard)
	if err := r.db.NewSelect().Model(b).
		Where("sab.social_account_id = ?", accountID).
		Where("sab.board_id = ?", boardID).
		Scan(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func upsertBoards(ctx context.Context, db bun.IDB, boards []models.SocialAccountBoard) error {
	if len(boards) == 0 {
		return nil
	}
	_, err := db.NewInsert().Model(&boards).
		On("CONFLICT (social_account_id, board_id) DO UPDATE").
		Set("name = EXCLUDED.name").
		Set("description = EXCLUDED.description").
		Set("privacy = EXCLUDED.privacy").
		Set("url = CASE WHEN EXCLUDED.url = '' THEN sab.url ELSE EXCLUDED.url END").
		// A single-board write never makes a listed board look older.
		Set("refreshed_at = GREATEST(sab.refreshed_at, EXCLUDED.refreshed_at)").
		Exec(ctx)
	return err
}

func (r *socialAccountBoardRepository) Replace(ctx context.Context, accountID string, boards []models.SocialAccountBoard, now time.Time) error {
	keep := make([]string, 0, len(boards))
	rows := make([]models.SocialAccountBoard, 0, len(boards))
	for _, b := range boards {
		if slices.Contains(keep, b.BoardID) {
			continue
		}
		keep = append(keep, b.BoardID)
		b.SocialAccountID = accountID
		b.IsDefault = false
		b.LastUsedAt = nil
		b.RefreshedAt = now
		rows = append(rows, b)
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		del := tx.NewDelete().Model((*models.SocialAccountBoard)(nil)).
			Where("social_account_id = ?", accountID)
		if len(keep) > 0 {
			del = del.Where("board_id NOT IN (?)", bun.List(keep))
		}
		if _, err := del.Exec(ctx); err != nil {
			return err
		}
		return upsertBoards(ctx, tx, rows)
	})
}

// unlistedAt marks a board stored outside a full listing.
var unlistedAt = time.Unix(0, 0).UTC()

func (r *socialAccountBoardRepository) Upsert(ctx context.Context, b models.SocialAccountBoard) error {
	if b.RefreshedAt.IsZero() {
		b.RefreshedAt = unlistedAt
	}
	return upsertBoards(ctx, r.db, []models.SocialAccountBoard{b})
}

func (r *socialAccountBoardRepository) WithAccountLock(ctx context.Context, accountID string, fn func(context.Context, SocialAccountBoardRepository) error) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "social_account_boards:"+accountID); err != nil {
			return err
		}
		return fn(ctx, &socialAccountBoardRepository{db: tx})
	})
}

func (r *socialAccountBoardRepository) SetDefault(ctx context.Context, accountID, boardID string) (bool, error) {
	var found bool
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		exists, err := RowsExist(ctx, tx.NewSelect().Model((*models.SocialAccountBoard)(nil)).
			Where("social_account_id = ?", accountID).
			Where("board_id = ?", boardID))
		if err != nil || !exists {
			return err
		}
		if _, err := tx.NewUpdate().Model((*models.SocialAccountBoard)(nil)).
			Set("is_default = false").
			Where("social_account_id = ?", accountID).
			Where("is_default").
			Where("board_id <> ?", boardID).
			Exec(ctx); err != nil {
			return err
		}
		res, err := tx.NewUpdate().Model((*models.SocialAccountBoard)(nil)).
			Set("is_default = true").
			Where("social_account_id = ?", accountID).
			Where("board_id = ?", boardID).
			Exec(ctx)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		found = n > 0
		return err
	})
	return found, err
}

func (r *socialAccountBoardRepository) TouchUsed(ctx context.Context, accountID, boardID string, at time.Time) error {
	_, err := r.db.NewUpdate().Model((*models.SocialAccountBoard)(nil)).
		Set("last_used_at = ?", at).
		Where("social_account_id = ?", accountID).
		Where("board_id = ?", boardID).
		Exec(ctx)
	return err
}
