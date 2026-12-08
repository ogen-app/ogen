package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// TelegramCodeSessionRepository keeps the one-time Telegram connect codes the
// browser polls, in zernio_connect_sessions. Unlike GetLive it also returns an
// expired session, so a poll can say the code expired rather than that it
// never existed. Rows carry a plain tenant_id the caller checks.
type TelegramCodeSessionRepository interface {
	Create(ctx context.Context, s *models.ZernioConnectSession) error
	// Get returns the session with id, expired or not; sql.ErrNoRows when
	// there is none.
	Get(ctx context.Context, id string) (*models.ZernioConnectSession, error)
	// Claim takes the next Zernio check of a code session: it moves
	// updated_at to now when it is at or before notAfter, and reports whether
	// it did. Two polls racing for the same check get one true between them.
	Claim(ctx context.Context, id string, notAfter, now time.Time) (bool, error)
	Delete(ctx context.Context, id string) error
}

type telegramCodeSessionRepository struct {
	db *bun.DB
}

// NewTelegramCodeSessionRepository returns the Bun-backed repository.
func NewTelegramCodeSessionRepository(db *bun.DB) TelegramCodeSessionRepository {
	return &telegramCodeSessionRepository{db: db}
}

func (r *telegramCodeSessionRepository) Create(ctx context.Context, s *models.ZernioConnectSession) error {
	_, err := r.db.NewInsert().Model(s).Exec(ctx)
	return err
}

func (r *telegramCodeSessionRepository) Get(ctx context.Context, id string) (*models.ZernioConnectSession, error) {
	s := new(models.ZernioConnectSession)
	err := r.db.NewSelect().Model(s).Where("zcs.id = ?", id).Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sql.ErrNoRows
	}
	return s, err
}

func (r *telegramCodeSessionRepository) Claim(ctx context.Context, id string, notAfter, now time.Time) (bool, error) {
	res, err := r.db.NewUpdate().Model((*models.ZernioConnectSession)(nil)).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("updated_at <= ?", notAfter).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *telegramCodeSessionRepository) Delete(ctx context.Context, id string) error {
	_, err := r.db.NewDelete().Model((*models.ZernioConnectSession)(nil)).Where("id = ?", id).Exec(ctx)
	return err
}
