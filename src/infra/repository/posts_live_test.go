package repository_test

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestPostUpdateLive(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	posts := repository.NewPostRepository(db)
	live := repository.NewLivePostRepository(db)

	published := seedSubmissionPost(t, posts, "camp-1", models.PostStatusPublished, "z-live")
	edit := *published
	edit.Content = "edited on Telegram"
	ok, err := live.UpdateLive(ctx, &edit, "z-live", "content", "updated_at")
	if err != nil || !ok {
		t.Fatalf("edit: ok=%v err=%v", ok, err)
	}
	got, _ := posts.GetByID(ctx, published.ID)
	if got.Content != "edited on Telegram" {
		t.Fatalf("content = %q, want the live edit saved", got.Content)
	}

	now := time.Now().UTC()
	gone := *published
	gone.UnpublishedAt = &now
	if ok, err := live.UpdateLive(ctx, &gone, "z-live", "unpublished_at", "updated_at"); err != nil || !ok {
		t.Fatalf("unpublish: ok=%v err=%v", ok, err)
	}
	if got, _ := posts.GetByID(ctx, published.ID); got.UnpublishedAt == nil {
		t.Fatal("unpublished_at not saved")
	}
	// Once deleted from the chat, a later edit is refused.
	if ok, _ := live.UpdateLive(ctx, &edit, "z-live", "content"); ok {
		t.Fatal("an edit after the delete must not save")
	}

	scheduled := seedSubmissionPost(t, posts, "camp-1", models.PostStatusScheduled, "z-sched")
	if ok, _ := live.UpdateLive(ctx, scheduled, "z-sched", "content"); ok {
		t.Fatal("a scheduled post is not live")
	}
	other := seedSubmissionPost(t, posts, "camp-1", models.PostStatusPublished, "z-a")
	if ok, _ := live.UpdateLive(ctx, other, "z-b", "content"); ok {
		t.Fatal("a different Zernio post must not save")
	}
}
