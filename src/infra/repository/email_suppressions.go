package repository

import (
	"context"
	"slices"
	"strings"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// EmailSuppressionRepository is the "do not mail" list. Entries
// are keyed by lower-cased email address; the repository normalises on both
// write and read so callers don't have to.
type EmailSuppressionRepository interface {
	// Upsert records (or refreshes) a suppression, keyed on (email, scope).
	Upsert(ctx context.Context, s *models.EmailSuppression) error
	// IsSuppressed reports whether mail of the given kind is blocked for email.
	// Marketing is blocked by any entry; transactional is blocked only by an
	// `all`-scope entry (hard bounce / complaint).
	IsSuppressed(ctx context.Context, email string, kind models.EmailKind) (bool, error)
	// RemoveMarketing deletes the marketing suppression for an address
	// (resubscribe, CON-155). Any `all`-scope row (hard bounce / complaint) is
	// left in place. A no-op when no marketing row exists.
	RemoveMarketing(ctx context.Context, email string) error
	// Standing reports which suppressions an address has.
	Standing(ctx context.Context, email string) (SuppressionStanding, error)
	// Suppressed returns which of emails have any suppression, normalised.
	Suppressed(ctx context.Context, emails []string) (map[string]bool, error)
}

// SuppressionStanding is what an address's suppressions block: Marketing is
// an unsubscribe from all marketing email, All a bounce or complaint that
// blocks everything.
type SuppressionStanding struct {
	Marketing bool
	All       bool
}

type emailSuppressionRepository struct {
	db *bun.DB
}

// NewEmailSuppressionRepository returns a Bun-backed EmailSuppressionRepository.
func NewEmailSuppressionRepository(db *bun.DB) EmailSuppressionRepository {
	return &emailSuppressionRepository{db: db}
}

// NormalizeEmail lower-cases and trims an address for stable suppression
// matching (email is the global identifier).
func NormalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func (r *emailSuppressionRepository) Upsert(ctx context.Context, s *models.EmailSuppression) error {
	s.Email = NormalizeEmail(s.Email)
	_, err := r.db.NewInsert().Model(s).
		On("CONFLICT (email, scope) DO UPDATE").
		Set("reason = EXCLUDED.reason").
		Set("source = EXCLUDED.source").
		Exec(ctx)
	return err
}

func (r *emailSuppressionRepository) IsSuppressed(ctx context.Context, email string, kind models.EmailKind) (bool, error) {
	email = NormalizeEmail(email)
	q := r.db.NewSelect().Model((*models.EmailSuppression)(nil)).Where("email = ?", email)
	if kind != models.EmailKindMarketing {
		q = q.Where("scope = ?", models.EmailSuppressionScopeAll)
	}
	return RowsExist(ctx, q)
}

func (r *emailSuppressionRepository) Standing(ctx context.Context, email string) (SuppressionStanding, error) {
	var scopes []models.EmailSuppressionScope
	err := r.db.NewSelect().Model((*models.EmailSuppression)(nil)).Column("scope").
		Where("email = ?", NormalizeEmail(email)).Scan(ctx, &scopes)
	var out SuppressionStanding
	for _, sc := range scopes {
		switch sc {
		case models.EmailSuppressionScopeMarketing:
			out.Marketing = true
		case models.EmailSuppressionScopeAll:
			out.All = true
		}
	}
	return out, err
}

func (r *emailSuppressionRepository) Suppressed(ctx context.Context, emails []string) (map[string]bool, error) {
	out := map[string]bool{}
	for chunk := range slices.Chunk(emails, importChunk) {
		var hit []string
		if err := r.db.NewSelect().Model((*models.EmailSuppression)(nil)).ColumnExpr("DISTINCT email").
			Where("email IN (?)", bun.List(chunk)).Scan(ctx, &hit); err != nil {
			return nil, err
		}
		for _, e := range hit {
			out[e] = true
		}
	}
	return out, nil
}

func (r *emailSuppressionRepository) RemoveMarketing(ctx context.Context, email string) error {
	_, err := r.db.NewDelete().
		Model((*models.EmailSuppression)(nil)).
		Where("email = ?", NormalizeEmail(email)).
		Where("scope = ?", models.EmailSuppressionScopeMarketing).
		Exec(ctx)
	return err
}
