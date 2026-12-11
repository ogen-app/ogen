package repository_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestAssistantRatings(t *testing.T) {
	db := openNotifDB(t)
	repo := repository.NewAssistantRatingRepository(db)
	ctx := tctx("t1")
	m := &models.AssistantMessage{ID: "m1", ScopeKind: "workspace", ScopeID: "t1", Role: "model", Content: "answer", CreatedBy: "u1"}
	if _, err := db.NewInsert().Model(m).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	if got, err := repo.Message(ctx, "m1"); err != nil || got.Role != "model" {
		t.Fatalf("message: %v %v", got, err)
	}
	if _, err := repo.Message(tctx("t2"), "m1"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("another workspace's message: %v", err)
	}
	if got, err := repo.Get(ctx, "m1", "u1"); err != nil || got != nil {
		t.Fatalf("no rating yet: %v %v", got, err)
	}

	r := &models.AssistantMessageRating{MessageID: "m1", UserID: "u1", Value: models.AssistantRatingDown,
		Reasons: models.StringSlice{"too_long"}, Comment: "long", FeedbackID: new("fb1")}
	if err := repo.Upsert(ctx, r); err != nil {
		t.Fatal(err)
	}
	created := r.CreatedAt
	time.Sleep(5 * time.Millisecond)
	// An overlapping up vote that read no rating carries no link; the saved
	// one stays.
	r2 := &models.AssistantMessageRating{MessageID: "m1", UserID: "u1", Value: models.AssistantRatingUp}
	if err := repo.Upsert(ctx, r2); err != nil {
		t.Fatal(err)
	}
	if r2.FeedbackID == nil || *r2.FeedbackID != "fb1" {
		t.Errorf("upsert returned link %v", r2.FeedbackID)
	}
	got, err := repo.Get(ctx, "m1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Value != models.AssistantRatingUp || len(got.Reasons) != 0 || got.Comment != "" || *got.FeedbackID != "fb1" {
		t.Errorf("after re-rating: %+v", got)
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.After(created) {
		t.Errorf("timestamps: created %v→%v updated %v", created, got.CreatedAt, got.UpdatedAt)
	}
	if ok, err := repo.Delete(ctx, "m1", "u1"); err != nil || !ok {
		t.Errorf("delete: %v %v", ok, err)
	}
	if ok, _ := repo.Delete(ctx, "m1", "u1"); ok {
		t.Error("deleted twice")
	}
}

func TestActivityRecentForUser(t *testing.T) {
	db := openMigratedDB(t)
	repo := repository.NewActivityRepository(db)
	now := time.Now().UTC()
	ev := func(id, user string, at time.Time) *models.ActivityEvent {
		return &models.ActivityEvent{ID: id, UserID: user, Category: "post", Type: "post_updated", OccurredAt: at}
	}
	if err := repo.Insert(tenantCtx(), []*models.ActivityEvent{
		ev("old", "u1", now.Add(-time.Hour)),
		ev("a", "u1", now.Add(-10*time.Minute)),
		ev("b", "u1", now.Add(-5*time.Minute)),
		ev("other-user", "u2", now.Add(-time.Minute)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.Insert(tctx("t2"), []*models.ActivityEvent{ev("other-ws", "u1", now.Add(-time.Minute))}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.RecentForUser(tenantCtx(), "u1", now.Add(-30*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != "b" || got[1].ID != "a" {
		t.Errorf("recent = %+v", got)
	}
	if got, _ := repo.RecentForUser(tenantCtx(), "u1", now.Add(-30*time.Minute), 1); len(got) != 1 {
		t.Errorf("limit: %d", len(got))
	}
}
