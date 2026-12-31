package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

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
	// trigger does if it is missing. An account whose address another
	// account's contact holds (the same address in another case) shares that
	// contact: it is the same mailbox. sql.ErrNoRows when the account is gone.
	ForAccount(ctx context.Context, accountID string) (*models.EmailContact, error)
	// ChooseTopics records choices on a contact, replacing earlier choices
	// for the same topics and leaving the rest. A non-nil lift, even an
	// empty one when every topic is being turned on, also removes the
	// address's marketing suppression and records lift, in the same
	// statement: of concurrent calls only the one that removes the
	// suppression records lift, so none overwrites another's choice. A nil
	// lift never touches the suppression. It reports whether it lifted;
	// sql.ErrNoRows when the contact is gone.
	ChooseTopics(ctx context.Context, id string, choices, lift map[string]models.TopicChoice) (bool, error)

	// List returns the contacts q selects with their derived columns, newest
	// first. An unknown audience is sql.ErrNoRows; bad conditions wrap
	// ErrInvalidCondition.
	List(ctx context.Context, q ContactQuery) ([]ContactRow, error)
	// GetRow is one contact with its derived columns; sql.ErrNoRows when
	// unknown.
	GetRow(ctx context.Context, id string) (*ContactRow, error)
	// Count counts what q selects (paging ignored), its workspaces and its
	// reach per active topic.
	Count(ctx context.Context, q ContactQuery) (ContactCounts, error)
	// Total is Count's total alone.
	Total(ctx context.Context, q ContactQuery) (int, error)
	// Reach is Count's reach per active topic alone.
	Reach(ctx context.Context, q ContactQuery) (map[string]int, error)
	// BroadcastReach counts who an audience reaches as a topic now. No
	// audience, or a deleted one, reaches nobody and leaves nobody out.
	BroadcastReach(ctx context.Context, audienceID, topic string) (BroadcastReach, error)
	// ReachableIDs returns, in id order after after, up to limit contacts of
	// the audience a send as topic reaches now: confirmed, not suppressed,
	// topic on. A deleted audience or an archived topic reaches nobody.
	ReachableIDs(ctx context.Context, audienceID, topic, after string, limit int) ([]string, error)
	// Workspaces lists each account's memberships.
	Workspaces(ctx context.Context, accountIDs []string) (map[string][]ContactWorkspace, error)

	// ExistingByEmail maps each address that already is a contact to its id,
	// read in db.
	ExistingByEmail(ctx context.Context, db bun.IDB, emails []string) (map[string]string, error)
	// InsertImported creates import contacts, skipping addresses that became
	// contacts meanwhile, and returns the created ids by address.
	InsertImported(ctx context.Context, db bun.IDB, in []ImportedContact, consent models.EmailConsent, confirmedAt *time.Time, topics map[string]models.TopicChoice) (map[string]string, error)
	// FillTopics records choices only for topics a contact hasn't chosen.
	FillTopics(ctx context.Context, db bun.IDB, ids []string, choices map[string]models.TopicChoice) error
	// Confirm marks a contact confirmed while its address is still address;
	// sql.ErrNoRows when it is gone or its address changed.
	Confirm(ctx context.Context, id, address string, at time.Time) error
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
	err := r.db.NewSelect().Model(c).Where("ec.account_id = ?", accountID).Scan(ctx)
	if !errors.Is(err, sql.ErrNoRows) {
		return c, err
	}
	err = r.db.NewSelect().Model(c).
		Where("lower(ec.email) = (SELECT lower(btrim(a.email)) FROM accounts a WHERE a.id = ?)", accountID).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return c, nil
}

func (r *emailContactRepository) ChooseTopics(ctx context.Context, id string, choices, lift map[string]models.TopicChoice) (bool, error) {
	patch, err := json.Marshal(choices)
	if err != nil {
		return false, err
	}
	liftPatch, err := json.Marshal(lift)
	if err != nil {
		return false, err
	}
	// A concurrent call waits on the suppression row the first one deletes,
	// then finds it gone and records only its own choices.
	var lifted bool
	err = r.db.NewRaw(`WITH lifted AS (
			DELETE FROM email_suppressions s USING email_contacts c
			 WHERE ? AND c.id = ? AND s.email = c.email AND s.scope = 'marketing'
			RETURNING 1)
		UPDATE email_contacts
		   SET topics = topics || CASE WHEN EXISTS (SELECT 1 FROM lifted) THEN ?::jsonb ELSE '{}'::jsonb END || ?::jsonb,
		       updated_at = now()
		 WHERE id = ?
		RETURNING EXISTS (SELECT 1 FROM lifted)`,
		lift != nil, id, string(liftPatch), string(patch), id).Scan(ctx, &lifted)
	return lifted, err
}
