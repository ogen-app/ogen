package repository

import (
	"context"
	"encoding/json"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// EmailContactRepository stores marketing contacts. Contacts are global, not
// tenant-scoped: an address is one contact however many workspaces it is in.
// An account's contact is created and kept in step by the
// accounts_email_contact trigger.
type EmailContactRepository interface {
	// GetByID returns one contact; sql.ErrNoRows when unknown.
	GetByID(ctx context.Context, id string) (*models.EmailContact, error)
	// GetByEmail returns the contact for an address, matched normalised;
	// sql.ErrNoRows when there is none.
	GetByEmail(ctx context.Context, email string) (*models.EmailContact, error)
	// ForAccount returns an account's contact, creating it the way the
	// trigger does if it is missing; sql.ErrNoRows when the account is gone.
	ForAccount(ctx context.Context, accountID string) (*models.EmailContact, error)
	// MergeTopics records choices on a contact, replacing earlier choices for
	// the same topics and leaving the rest.
	MergeTopics(ctx context.Context, db bun.IDB, id string, choices map[string]models.TopicChoice) error
}

type emailContactRepository struct {
	db *bun.DB
}

// NewEmailContactRepository returns a Bun-backed EmailContactRepository.
func NewEmailContactRepository(db *bun.DB) EmailContactRepository {
	return &emailContactRepository{db: db}
}

func (r *emailContactRepository) GetByID(ctx context.Context, id string) (*models.EmailContact, error) {
	c := new(models.EmailContact)
	if err := r.db.NewSelect().Model(c).Where("ec.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (r *emailContactRepository) GetByEmail(ctx context.Context, email string) (*models.EmailContact, error) {
	c := new(models.EmailContact)
	if err := r.db.NewSelect().Model(c).Where("lower(ec.email) = ?", NormalizeEmail(email)).Scan(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (r *emailContactRepository) ForAccount(ctx context.Context, accountID string) (*models.EmailContact, error) {
	// The id matches the one the trigger derives, so a later trigger run finds
	// this row by account_id.
	if _, err := r.db.NewRaw(`INSERT INTO email_contacts (id, email, account_id, name, source, confirmed_at)
		SELECT 'ec' || substr(md5('email_contact:' || a.id), 1, 14), lower(btrim(a.email)), a.id, a.name, 'account', now()
		  FROM accounts a WHERE a.id = ?
		ON CONFLICT DO NOTHING`, accountID).Exec(ctx); err != nil {
		return nil, err
	}
	c := new(models.EmailContact)
	if err := r.db.NewSelect().Model(c).Where("ec.account_id = ?", accountID).Scan(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (r *emailContactRepository) MergeTopics(ctx context.Context, db bun.IDB, id string, choices map[string]models.TopicChoice) error {
	if len(choices) == 0 {
		return nil
	}
	patch, err := json.Marshal(choices)
	if err != nil {
		return err
	}
	res, err := db.NewUpdate().Model((*models.EmailContact)(nil)).
		Set("topics = topics || ?::jsonb", string(patch)).
		Set("updated_at = now()").
		Where("id = ?", id).
		Exec(ctx)
	return oneRow(res, err)
}
