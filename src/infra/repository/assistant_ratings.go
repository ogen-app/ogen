package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// AssistantRatingRepository stores users' thumbs on Assistant answers, in the
// context's tenant.
type AssistantRatingRepository interface {
	// Message loads an Assistant message; sql.ErrNoRows when there is none
	// in the tenant.
	Message(ctx context.Context, id string) (*models.AssistantMessage, error)
	// Get loads the user's rating of a message; nil when there is none.
	Get(ctx context.Context, messageID, userID string) (*models.AssistantMessageRating, error)
	// Upsert writes the user's rating of a message. A saved report link is
	// kept when r has none, and r.FeedbackID is left as saved.
	Upsert(ctx context.Context, r *models.AssistantMessageRating) error
	// Delete removes the user's rating of a message; false when there was none.
	Delete(ctx context.Context, messageID, userID string) (bool, error)
}

type assistantRatingRepository struct {
	db *bun.DB
}

// NewAssistantRatingRepository returns the bun-backed AssistantRatingRepository.
func NewAssistantRatingRepository(db *bun.DB) AssistantRatingRepository {
	return &assistantRatingRepository{db: db}
}

func (r *assistantRatingRepository) Message(ctx context.Context, id string) (*models.AssistantMessage, error) {
	m := new(models.AssistantMessage)
	if err := r.db.NewSelect().Model(m).Where("asm.id = ?", id).Scan(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

func (r *assistantRatingRepository) Get(ctx context.Context, messageID, userID string) (*models.AssistantMessageRating, error) {
	rt := new(models.AssistantMessageRating)
	err := r.db.NewSelect().Model(rt).
		Where("amr.message_id = ?", messageID).
		Where("amr.user_id = ?", userID).
		Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return rt, nil
}

func (r *assistantRatingRepository) Upsert(ctx context.Context, rt *models.AssistantMessageRating) error {
	if rt.Reasons == nil {
		rt.Reasons = models.StringSlice{}
	}
	_, err := r.db.NewInsert().Model(rt).
		ExcludeColumn("created_at", "updated_at").
		On("CONFLICT (message_id, user_id) DO UPDATE").
		Set("value = EXCLUDED.value").
		Set("reasons = EXCLUDED.reasons").
		Set("comment = EXCLUDED.comment").
		Set("feedback_id = COALESCE(EXCLUDED.feedback_id, amr.feedback_id)").
		Set("updated_at = now()").
		Returning("feedback_id, created_at, updated_at").
		Exec(ctx)
	return err
}

func (r *assistantRatingRepository) Delete(ctx context.Context, messageID, userID string) (bool, error) {
	res, err := r.db.NewDelete().Model((*models.AssistantMessageRating)(nil)).
		Where("amr.message_id = ?", messageID).
		Where("amr.user_id = ?", userID).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
