package repository

import (
	"context"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// EmailLibraryRepository stores the broadcast editor's team-wide library:
// saved blocks and uploaded images.
type EmailLibraryRepository interface {
	// ListSavedBlocks returns saved blocks by name.
	ListSavedBlocks(ctx context.Context) ([]models.EmailSavedBlock, error)
	// GetSavedBlock returns one saved block; sql.ErrNoRows when unknown.
	GetSavedBlock(ctx context.Context, id string) (*models.EmailSavedBlock, error)
	CreateSavedBlock(ctx context.Context, b *models.EmailSavedBlock) error
	// UpdateSavedBlock replaces the name, description and blocks;
	// sql.ErrNoRows when unknown.
	UpdateSavedBlock(ctx context.Context, b *models.EmailSavedBlock) error
	// DeleteSavedBlock deletes one; sql.ErrNoRows when unknown.
	DeleteSavedBlock(ctx context.Context, id string) error

	// ImageBySHA returns the image with these bytes; sql.ErrNoRows when none.
	ImageBySHA(ctx context.Context, sha string) (*models.EmailImage, error)
	// CreateImage records an image. The same bytes stored at once by two
	// uploads keep the first row, which im is filled from.
	CreateImage(ctx context.Context, im *models.EmailImage) error
	// ListImages pages the library newest first.
	ListImages(ctx context.Context, limit int, cursorAt time.Time, cursorID string) ([]models.EmailImage, error)
}

type emailLibraryRepository struct {
	db *bun.DB
}

// NewEmailLibraryRepository returns a Bun-backed EmailLibraryRepository.
func NewEmailLibraryRepository(db *bun.DB) EmailLibraryRepository {
	return &emailLibraryRepository{db: db}
}

func (r *emailLibraryRepository) ListSavedBlocks(ctx context.Context) ([]models.EmailSavedBlock, error) {
	var out []models.EmailSavedBlock
	return out, r.db.NewSelect().Model(&out).OrderExpr("lower(esb.name), esb.id").Scan(ctx)
}

func (r *emailLibraryRepository) GetSavedBlock(ctx context.Context, id string) (*models.EmailSavedBlock, error) {
	b := new(models.EmailSavedBlock)
	if err := r.db.NewSelect().Model(b).Where("esb.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func (r *emailLibraryRepository) CreateSavedBlock(ctx context.Context, b *models.EmailSavedBlock) error {
	_, err := r.db.NewInsert().Model(b).Returning("*").Exec(ctx)
	return err
}

func (r *emailLibraryRepository) UpdateSavedBlock(ctx context.Context, b *models.EmailSavedBlock) error {
	return oneRow(r.db.NewUpdate().Model(b).
		Column("name", "description", "blocks", "updated_by").
		Set("updated_at = now()").
		WherePK().Returning("*").Exec(ctx))
}

func (r *emailLibraryRepository) DeleteSavedBlock(ctx context.Context, id string) error {
	return oneRow(r.db.NewDelete().Model((*models.EmailSavedBlock)(nil)).Where("id = ?", id).Exec(ctx))
}

func (r *emailLibraryRepository) ImageBySHA(ctx context.Context, sha string) (*models.EmailImage, error) {
	im := new(models.EmailImage)
	if err := r.db.NewSelect().Model(im).Where("eim.sha256 = ?", sha).Scan(ctx); err != nil {
		return nil, err
	}
	return im, nil
}

func (r *emailLibraryRepository) CreateImage(ctx context.Context, im *models.EmailImage) error {
	if _, err := r.db.NewInsert().Model(im).On("CONFLICT (sha256) DO NOTHING").Exec(ctx); err != nil {
		return err
	}
	return r.db.NewSelect().Model(im).Where("eim.sha256 = ?", im.SHA256).Scan(ctx)
}

func (r *emailLibraryRepository) ListImages(ctx context.Context, limit int, cursorAt time.Time, cursorID string) ([]models.EmailImage, error) {
	var out []models.EmailImage
	q := r.db.NewSelect().Model(&out)
	if cursorID != "" {
		q = q.Where("(eim.created_at, eim.id) < (?, ?)", cursorAt, cursorID)
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	return out, q.OrderExpr("eim.created_at DESC, eim.id DESC").Scan(ctx)
}
