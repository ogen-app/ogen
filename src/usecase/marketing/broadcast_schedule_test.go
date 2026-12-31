package marketing

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

// racingBroadcasts is a broadcast saved again between its review and the
// lock that schedules it: the locked row has a later updated_at.
type racingBroadcasts struct {
	repository.EmailBroadcastRepository
	b         models.EmailBroadcast
	savedAt   time.Time
	scheduled bool
}

func (r *racingBroadcasts) Get(context.Context, string) (*models.EmailBroadcast, error) {
	cp := r.b
	return &cp, nil
}

func (r *racingBroadcasts) Schedule(ctx context.Context, _, _, _ string, _ time.Time, check func(context.Context, *models.EmailBroadcast) error, _ repository.TxFunc) (*models.EmailBroadcast, error) {
	locked := r.b
	locked.UpdatedAt = r.savedAt
	if err := check(ctx, &locked); err != nil {
		return nil, err
	}
	r.scheduled = true
	return &locked, nil
}

type oneTopic struct {
	repository.EmailTopicRepository
}

func (oneTopic) Get(context.Context, string) (*models.EmailTopic, error) {
	return &models.EmailTopic{Key: models.TopicProductUpdates, Name: "Product updates"}, nil
}

type oneAudience struct {
	repository.EmailAudienceRepository
}

func (oneAudience) Get(context.Context, string) (*models.EmailAudience, error) {
	return &models.EmailAudience{ID: "a1", Name: "Everyone"}, nil
}

type reachOne struct {
	repository.EmailContactRepository
}

func (reachOne) BroadcastReach(context.Context, string, string) (repository.BroadcastReach, error) {
	return repository.BroadcastReach{Total: 1, Reachable: 1}, nil
}

// TestScheduleRefusesADraftSavedAfterReview reviews the draft outside the
// lock, so it refuses when the locked row was saved since, and schedules
// when it wasn't.
func TestScheduleRefusesADraftSavedAfterReview(t *testing.T) {
	reviewedAt := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	repo := &racingBroadcasts{b: models.EmailBroadcast{
		ID: "b1", Name: "News", Subject: "News", Topic: models.TopicProductUpdates, AudienceID: "a1",
		Status: models.BroadcastDraft, UpdatedAt: reviewedAt,
		Content: json.RawMessage(`[{"id":"p","type":"paragraph","content":[{"type":"text","text":"Hi"}]}]`),
	}, savedAt: reviewedAt.Add(time.Millisecond)}
	svc := NewBroadcasts(BroadcastsDeps{
		Repo: repo, Topics: oneTopic{}, Audiences: oneAudience{}, Contacts: reachOne{},
		Mail: queues.EmailDeps{LinkBaseURL: "https://api.ogen.test", LinkSecret: func(context.Context) (string, error) { return "s", nil }},
	})

	if _, _, err := svc.Schedule(t.Context(), "b1", time.Time{}, "op"); !errors.Is(err, ErrChanged) || repo.scheduled {
		t.Fatalf("schedule of a draft saved after review = %v (scheduled %v), want ErrChanged", err, repo.scheduled)
	}
	repo.savedAt = reviewedAt
	if _, checks, err := svc.Schedule(t.Context(), "b1", time.Time{}, "op"); err != nil || !repo.scheduled || len(checks) == 0 {
		t.Fatalf("schedule of an unchanged draft = %v, %d checks, scheduled %v", err, len(checks), repo.scheduled)
	}
}
