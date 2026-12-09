package repository_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestPostLockLive(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	posts := repository.NewPostRepository(db)
	live := repository.NewLivePostRepository(db)

	published := seedSubmissionPost(t, posts, "camp-1", models.PostStatusPublished, "z-live")
	ok, err := live.LockLive(ctx, published.ID, "z-live", func(_ context.Context, cur *models.Post, save func(...string) error) error {
		cur.Content = "edited on Telegram"
		return save("content")
	})
	if err != nil || !ok {
		t.Fatalf("edit: ok=%v err=%v", ok, err)
	}
	if got, _ := posts.GetByID(ctx, published.ID); got.Content != "edited on Telegram" {
		t.Fatalf("content = %q, want the live edit saved", got.Content)
	}

	notLive := func(postID, held string) {
		t.Helper()
		ran := false
		ok, err := live.LockLive(ctx, postID, held, func(context.Context, *models.Post, func(...string) error) error {
			ran = true
			return nil
		})
		if err != nil || ok || ran {
			t.Fatalf("not live: ok=%v ran=%v err=%v", ok, ran, err)
		}
	}
	scheduled := seedSubmissionPost(t, posts, "camp-1", models.PostStatusScheduled, "z-sched")
	notLive(scheduled.ID, "z-sched")
	notLive(published.ID, "z-other")

	now := time.Now().UTC()
	if _, err := live.LockLive(ctx, published.ID, "z-live", func(_ context.Context, cur *models.Post, save func(...string) error) error {
		cur.UnpublishedAt = &now
		return save("unpublished_at")
	}); err != nil {
		t.Fatal(err)
	}
	notLive(published.ID, "z-live") // deleted from the chat
}

// Two changes of one post run one after the other, so the text saved last is
// the text Telegram got last.
func TestPostLockLiveSerializes(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	posts := repository.NewPostRepository(db)
	live := repository.NewLivePostRepository(db)
	post := seedSubmissionPost(t, posts, "camp-1", models.PostStatusPublished, "z-order")

	var (
		mu    sync.Mutex
		order []string
	)
	entered := make(chan struct{})
	release := make(chan struct{})
	edit := func(text string, hold bool) {
		_, err := live.LockLive(ctx, post.ID, "z-order", func(_ context.Context, cur *models.Post, save func(...string) error) error {
			mu.Lock()
			order = append(order, text) // the "Telegram" call
			mu.Unlock()
			if hold {
				close(entered)
				<-release
			}
			cur.Content = text
			return save("content")
		})
		if err != nil {
			t.Errorf("%s: %v", text, err)
		}
	}

	var wg sync.WaitGroup
	wg.Go(func() { edit("A", true) })
	<-entered
	wg.Go(func() { edit("B", false) })
	time.Sleep(200 * time.Millisecond) // B must be waiting on A's lock
	mu.Lock()
	if len(order) != 1 {
		mu.Unlock()
		close(release)
		wg.Wait()
		t.Fatalf("calls before A released = %v, want only A", order)
	}
	mu.Unlock()
	close(release)
	wg.Wait()

	if got, _ := posts.GetByID(ctx, post.ID); got.Content != "B" || order[1] != "B" {
		t.Fatalf("stored = %q, order = %v; want B saved after it reached Telegram last", got.Content, order)
	}
}
