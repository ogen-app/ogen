package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// PostVersionRepository handles persistence of post content version snapshots.
type PostVersionRepository interface {
	// Create and CreateNext credit a version with no CreatedBy to the user
	// ctx acts for.
	Create(ctx context.Context, version *models.PostVersion) error
	// CreateNext inserts version with the next free version_number for its
	// post, overwriting version.VersionNumber. The post row is locked for the
	// duration, so concurrent writers never collide on (post_id, version_number).
	CreateNext(ctx context.Context, version *models.PostVersion) error
	ListByPostID(ctx context.Context, postID string) ([]models.PostVersion, error)
	GetLatestByPostID(ctx context.Context, postID string) (*models.PostVersion, error)
	GetByPostIDAndVersionNumber(ctx context.Context, postID string, versionNumber int) (*models.PostVersion, error)
	CountByPostID(ctx context.Context, postID string) (int, error)
	// EditedPostIDs are those of postIDs a person has saved copy for: a
	// user version other than the post assistant's snapshot of the post as
	// it was.
	EditedPostIDs(ctx context.Context, postIDs []string) ([]string, error)
}

type postVersionRepository struct {
	db *bun.DB
}

func NewPostVersionRepository(db *bun.DB) PostVersionRepository {
	return &postVersionRepository{db: db}
}

// stampCreatedBy credits a version saved without a CreatedBy to the user
// the context acts for, if any.
func stampCreatedBy(ctx context.Context, version *models.PostVersion) {
	if version.CreatedBy == "" {
		version.CreatedBy, _ = logging.UserIDFrom(ctx)
	}
}

func (r *postVersionRepository) Create(ctx context.Context, version *models.PostVersion) error {
	stampCreatedBy(ctx, version)
	_, err := r.db.NewInsert().Model(version).Exec(ctx)
	return err
}

func (r *postVersionRepository) CreateNext(ctx context.Context, version *models.PostVersion) error {
	stampCreatedBy(ctx, version)
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var locked string
		if err := tx.NewSelect().
			Model((*models.Post)(nil)).
			Column("po.id").
			Where("po.id = ?", version.PostID).
			For("UPDATE").
			Scan(ctx, &locked); err != nil {
			return err
		}
		return insertNextVersion(ctx, tx, version)
	})
}

// insertNextVersion inserts version with the next free version_number for its
// post. The caller holds the post's row lock in tx, so the number can't race.
func insertNextVersion(ctx context.Context, tx bun.Tx, version *models.PostVersion) error {
	var latest int
	if err := tx.NewSelect().
		Model((*models.PostVersion)(nil)).
		ColumnExpr("COALESCE(MAX(pv.version_number), 0)").
		Where("pv.post_id = ?", version.PostID).
		Scan(ctx, &latest); err != nil {
		return err
	}
	version.VersionNumber = latest + 1
	_, err := tx.NewInsert().Model(version).Exec(ctx)
	return err
}

func (r *postVersionRepository) ListByPostID(ctx context.Context, postID string) ([]models.PostVersion, error) {
	var versions []models.PostVersion
	err := r.db.NewSelect().
		Model(&versions).
		Where("pv.post_id = ?", postID).
		OrderExpr("pv.version_number ASC").
		Scan(ctx)
	return versions, err
}

func (r *postVersionRepository) GetLatestByPostID(ctx context.Context, postID string) (*models.PostVersion, error) {
	version := new(models.PostVersion)
	err := r.db.NewSelect().
		Model(version).
		Where("pv.post_id = ?", postID).
		OrderExpr("pv.version_number DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return version, nil
}

func (r *postVersionRepository) GetByPostIDAndVersionNumber(ctx context.Context, postID string, versionNumber int) (*models.PostVersion, error) {
	version := new(models.PostVersion)
	err := r.db.NewSelect().
		Model(version).
		Where("pv.post_id = ?", postID).
		Where("pv.version_number = ?", versionNumber).
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return version, nil
}

func (r *postVersionRepository) CountByPostID(ctx context.Context, postID string) (int, error) {
	return CountRows(ctx, r.db.NewSelect().
		Model((*models.PostVersion)(nil)).
		Where("post_id = ?", postID))
}

func (r *postVersionRepository) EditedPostIDs(ctx context.Context, postIDs []string) ([]string, error) {
	ids := []string{}
	if len(postIDs) == 0 {
		return ids, nil
	}
	err := r.db.NewSelect().
		Model((*models.PostVersion)(nil)).
		ColumnExpr("DISTINCT pv.post_id").
		Where("pv.post_id IN (?)", bun.List(postIDs)).
		Where("pv.creator = ?", models.PostVersionCreatorUser).
		Where("pv.note <> ?", models.PostVersionNoteInitial).
		Scan(ctx, &ids)
	return ids, err
}
