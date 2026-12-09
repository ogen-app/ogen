package repository_test

import (
	"context"
	"errors"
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

	versions := repository.NewPostVersionRepository(db)
	published := seedSubmissionPost(t, posts, "camp-1", models.PostStatusPublished, "z-live")
	version := func(content, note string) *models.PostVersion {
		id, _ := models.NewID()
		return &models.PostVersion{ID: id, PostID: published.ID, Content: content, Note: note, Creator: models.PostVersionCreatorUser}
	}
	ok, err := live.LockLive(ctx, published.ID, "z-live", func(_ context.Context, cur *models.Post, tx repository.LiveTx) error {
		if err := tx.AddVersion(version(cur.Content, "before")); err != nil {
			return err
		}
		cur.Content = "edited on Telegram"
		if err := tx.Save("content"); err != nil {
			return err
		}
		return tx.AddVersion(version(cur.Content, "after"))
	})
	if err != nil || !ok {
		t.Fatalf("edit: ok=%v err=%v", ok, err)
	}
	if got, _ := posts.GetByID(ctx, published.ID); got.Content != "edited on Telegram" {
		t.Fatalf("content = %q, want the live edit saved", got.Content)
	}
	saved, err := versions.ListByPostID(ctx, published.ID)
	if err != nil || len(saved) != 2 || saved[0].Content != "body" || saved[1].VersionNumber != saved[0].VersionNumber+1 {
		t.Fatalf("versions = %+v, %v; want before and after, numbered in order", saved, err)
	}

	// A failed change keeps neither the text nor its versions.
	_, err = live.LockLive(ctx, published.ID, "z-live", func(_ context.Context, cur *models.Post, tx repository.LiveTx) error {
		if err := tx.AddVersion(version(cur.Content, "before")); err != nil {
			return err
		}
		return errors.New("telegram down")
	})
	if err == nil {
		t.Fatal("want the change's error")
	}
	if n, _ := versions.CountByPostID(ctx, published.ID); n != 2 {
		t.Fatalf("versions = %d after a failed change, want 2", n)
	}

	notLive := func(postID, held string) {
		t.Helper()
		ran := false
		ok, err := live.LockLive(ctx, postID, held, func(context.Context, *models.Post, repository.LiveTx) error {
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
	if _, err := live.LockLive(ctx, published.ID, "z-live", func(_ context.Context, cur *models.Post, tx repository.LiveTx) error {
		cur.UnpublishedAt = &now
		return tx.Save("unpublished_at")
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
		_, err := live.LockLive(ctx, post.ID, "z-order", func(_ context.Context, cur *models.Post, tx repository.LiveTx) error {
			mu.Lock()
			order = append(order, text) // the "Telegram" call
			mu.Unlock()
			if hold {
				close(entered)
				<-release
			}
			cur.Content = text
			return tx.Save("content")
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
