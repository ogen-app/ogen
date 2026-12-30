package repository

import (
	"context"
	"slices"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// EmailAudienceRepository stores marketing lists and segments. Audiences are
// global, not tenant-scoped.
type EmailAudienceRepository interface {
	// List returns audiences of kind (empty for both), by name.
	List(ctx context.Context, kind models.EmailAudienceKind) ([]models.EmailAudience, error)
	// Get returns one audience; sql.ErrNoRows when unknown.
	Get(ctx context.Context, id string) (*models.EmailAudience, error)
	// StaticByName returns the oldest static list called name, ignoring
	// case, read in db; sql.ErrNoRows when there is none.
	StaticByName(ctx context.Context, db bun.IDB, name string) (*models.EmailAudience, error)
	// LockListName holds, until db's transaction ends, the lock on name
	// (ignoring case) that makes finding-or-creating a list by it one at a
	// time.
	LockListName(ctx context.Context, db bun.IDB, name string) error
	// Create inserts an audience, in db when it isn't nil.
	Create(ctx context.Context, db bun.IDB, a *models.EmailAudience) error
	// Update sets the name and rules; sql.ErrNoRows when unknown.
	Update(ctx context.Context, a *models.EmailAudience) error
	// Delete removes an audience and its memberships; sql.ErrNoRows when
	// unknown.
	Delete(ctx context.Context, id string) error
	// AddMembers adds contacts to a static list, in db when it isn't nil,
	// returning how many were new. Unknown contact ids are skipped.
	AddMembers(ctx context.Context, db bun.IDB, audienceID string, contactIDs []string, by string) (int, error)
	// RemoveMembers takes contacts out of a static list, returning how many
	// were in it.
	RemoveMembers(ctx context.Context, audienceID string, contactIDs []string) (int, error)
	// ListsFor returns the static and synced lists a contact is in.
	ListsFor(ctx context.Context, contactID string) ([]models.EmailAudience, error)
}

type emailAudienceRepository struct {
	db *bun.DB
}

// NewEmailAudienceRepository returns a Bun-backed EmailAudienceRepository.
func NewEmailAudienceRepository(db *bun.DB) EmailAudienceRepository {
	return &emailAudienceRepository{db: db}
}

func (r *emailAudienceRepository) List(ctx context.Context, kind models.EmailAudienceKind) ([]models.EmailAudience, error) {
	var out []models.EmailAudience
	q := r.db.NewSelect().Model(&out).OrderExpr("lower(ea.name), ea.id")
	if kind != "" {
		q = q.Where("ea.kind = ?", kind)
	}
	return out, q.Scan(ctx)
}

func (r *emailAudienceRepository) Get(ctx context.Context, id string) (*models.EmailAudience, error) {
	a := new(models.EmailAudience)
	if err := r.db.NewSelect().Model(a).Where("ea.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return a, nil
}

func (r *emailAudienceRepository) StaticByName(ctx context.Context, db bun.IDB, name string) (*models.EmailAudience, error) {
	a := new(models.EmailAudience)
	err := db.NewSelect().Model(a).
		Where("ea.kind = ?", models.AudienceList).
		Where("ea.group_id IS NULL").
		Where("lower(ea.name) = lower(?)", name).
		OrderExpr("ea.created_at, ea.id").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (r *emailAudienceRepository) LockListName(ctx context.Context, db bun.IDB, name string) error {
	_, err := db.NewRaw("SELECT pg_advisory_xact_lock(hashtext('email_audience_list'), hashtext(lower(?)))", name).Exec(ctx)
	return err
}

func (r *emailAudienceRepository) Create(ctx context.Context, db bun.IDB, a *models.EmailAudience) error {
	if db == nil {
		db = r.db
	}
	_, err := db.NewInsert().Model(a).Returning("created_at, updated_at").Exec(ctx)
	return err
}

func (r *emailAudienceRepository) Update(ctx context.Context, a *models.EmailAudience) error {
	res, err := r.db.NewUpdate().Model(a).
		Column("name", "rules").
		Set("updated_at = now()").
		WherePK().
		Returning("kind, group_id, created_by, created_at, updated_at").
		Exec(ctx)
	return oneRow(res, err)
}

func (r *emailAudienceRepository) Delete(ctx context.Context, id string) error {
	res, err := r.db.NewDelete().Model((*models.EmailAudience)(nil)).Where("id = ?", id).Exec(ctx)
	return oneRow(res, err)
}

func (r *emailAudienceRepository) AddMembers(ctx context.Context, db bun.IDB, audienceID string, contactIDs []string, by string) (int, error) {
	if db == nil {
		db = r.db
	}
	added := 0
	for chunk := range slices.Chunk(contactIDs, importChunk) {
		res, err := db.NewRaw(`INSERT INTO email_audience_members (audience_id, contact_id, added_by)
			SELECT ?, ec.id, ? FROM email_contacts ec WHERE ec.id IN (?)
			ON CONFLICT DO NOTHING`, audienceID, by, bun.List(chunk)).Exec(ctx)
		if err != nil {
			return added, err
		}
		n, _ := res.RowsAffected()
		added += int(n)
	}
	return added, nil
}

func (r *emailAudienceRepository) RemoveMembers(ctx context.Context, audienceID string, contactIDs []string) (int, error) {
	if len(contactIDs) == 0 {
		return 0, nil
	}
	res, err := r.db.NewDelete().TableExpr("email_audience_members").
		Where("audience_id = ?", audienceID).
		Where("contact_id IN (?)", bun.List(contactIDs)).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (r *emailAudienceRepository) ListsFor(ctx context.Context, contactID string) ([]models.EmailAudience, error) {
	var out []models.EmailAudience
	err := r.db.NewSelect().Model(&out).
		Where("ea.kind = ?", models.AudienceList).
		Where(`EXISTS (SELECT 1 FROM email_contacts ec, email_audiences a WHERE ec.id = ? AND a.id = ea.id AND `+listMemberSQL+`)`, contactID).
		OrderExpr("lower(ea.name), ea.id").
		Scan(ctx)
	return out, err
}
