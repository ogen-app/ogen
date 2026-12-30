package repository

import (
	"context"
	"database/sql"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// EmailTopicRepository stores the topics marketing email is sent under.
// Topics are global, not tenant-scoped.
type EmailTopicRepository interface {
	// List returns topics in position order, archived ones last.
	List(ctx context.Context, includeArchived bool) ([]models.EmailTopic, error)
	// Get returns one topic, archived or not; sql.ErrNoRows when unknown.
	Get(ctx context.Context, key string) (*models.EmailTopic, error)
	// Create inserts a topic at the end of the order.
	Create(ctx context.Context, t *models.EmailTopic) error
	// Update sets a topic's name, description and position; sql.ErrNoRows
	// when unknown.
	Update(ctx context.Context, t *models.EmailTopic) error
	// Archive stamps archived_at once; sql.ErrNoRows when unknown.
	Archive(ctx context.Context, key string, at time.Time) error
}

type emailTopicRepository struct {
	db *bun.DB
}

// NewEmailTopicRepository returns a Bun-backed EmailTopicRepository.
func NewEmailTopicRepository(db *bun.DB) EmailTopicRepository {
	return &emailTopicRepository{db: db}
}

func (r *emailTopicRepository) List(ctx context.Context, includeArchived bool) ([]models.EmailTopic, error) {
	var out []models.EmailTopic
	q := r.db.NewSelect().Model(&out).OrderExpr("etp.archived_at IS NOT NULL, etp.position, etp.key")
	if !includeArchived {
		q = q.Where("etp.archived_at IS NULL")
	}
	return out, q.Scan(ctx)
}

func (r *emailTopicRepository) Get(ctx context.Context, key string) (*models.EmailTopic, error) {
	t := new(models.EmailTopic)
	if err := r.db.NewSelect().Model(t).Where("etp.key = ?", key).Scan(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

func (r *emailTopicRepository) Create(ctx context.Context, t *models.EmailTopic) error {
	_, err := r.db.NewInsert().Model(t).
		Value("position", "(SELECT COALESCE(max(position), 0) + 1 FROM email_topics)").
		Returning("position, created_at").
		Exec(ctx)
	return err
}

func (r *emailTopicRepository) Update(ctx context.Context, t *models.EmailTopic) error {
	res, err := r.db.NewUpdate().Model(t).
		Column("name", "description", "position").
		WherePK().
		Exec(ctx)
	return oneRow(res, err)
}

func (r *emailTopicRepository) Archive(ctx context.Context, key string, at time.Time) error {
	res, err := r.db.NewUpdate().Model((*models.EmailTopic)(nil)).
		Set("archived_at = COALESCE(archived_at, ?)", at).
		Where("key = ?", key).
		Exec(ctx)
	return oneRow(res, err)
}

// oneRow turns an update that matched nothing into sql.ErrNoRows.
func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
