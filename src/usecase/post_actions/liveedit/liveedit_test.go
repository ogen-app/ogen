package liveedit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakeZernio struct {
	editErr     error
	edited      []string // postID|platform|account|content
	unpublished []string
}

func (f *fakeZernio) EditPost(_ context.Context, postID, platform, accountID, content string) error {
	f.edited = append(f.edited, postID+"|"+platform+"|"+accountID+"|"+content)
	return f.editErr
}

func (f *fakeZernio) UnpublishPost(_ context.Context, postID, platform, accountID string) error {
	f.unpublished = append(f.unpublished, postID+"|"+platform+"|"+accountID)
	return nil
}

// fakePosts runs LockLive against stored, the post as the database holds it.
type fakePosts struct {
	stored   *models.Post
	columns  [][]string
	versions []models.PostVersion
	movedOn  bool
}

func (f *fakePosts) LockLive(ctx context.Context, _, _ string, fn func(context.Context, *models.Post, repository.LiveTx) error) (bool, error) {
	if f.movedOn {
		return false, nil
	}
	cur := *f.stored
	tx := &fakeTx{}
	if err := fn(ctx, &cur, tx); err != nil {
		return true, err // rolled back: nothing below is kept
	}
	f.columns = append(f.columns, tx.columns...)
	f.versions = append(f.versions, tx.versions...)
	if len(tx.columns) > 0 {
		*f.stored = cur
	}
	return true, nil
}

// fakeTx collects what a locked change saves; LockLive keeps it only when the
// change succeeds, as the transaction commits or rolls back.
type fakeTx struct {
	columns  [][]string
	versions []models.PostVersion
}

func (t *fakeTx) Save(columns ...string) error {
	t.columns = append(t.columns, columns)
	return nil
}

func (t *fakeTx) AddVersion(v *models.PostVersion) error {
	t.versions = append(t.versions, *v)
	return nil
}

var now = time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC)

func livePost() *models.Post {
	published := now.Add(-2 * time.Hour)
	return &models.Post{
		ID: "post-1", Status: models.PostStatusPublished, PublisherPostID: "zp-1",
		PlatformPostType: "text-post", Content: "**Ogen 1.4** is out", PublishedAt: &published,
		PublishedResults: `[{"platform":"telegram","accountId":"acc-1","status":"published"}]`,
		Platform: &models.Platform{
			ZernioID: "telegram", LiveEditSupported: true,
			TextConstraints: models.TextConstraints{MaxContentChars: 20, PerPostType: map[string]int{"image-post": 10}},
		},
	}
}

func newService() (*Service, *fakeZernio, *fakePosts) {
	z, p := &fakeZernio{}, &fakePosts{stored: livePost()}
	return &Service{Zernio: z, Posts: p, Now: func() time.Time { return now }}, z, p
}

func TestEdit(t *testing.T) {
	svc, z, posts := newService()
	post := livePost()
	if err := svc.Edit(t.Context(), post, "**Ogen 1.4.1** is out"); err != nil {
		t.Fatal(err)
	}
	if len(z.edited) != 1 || z.edited[0] != "zp-1|telegram|acc-1|<b>Ogen 1.4.1</b> is out" {
		t.Fatalf("edited = %v", z.edited)
	}
	if post.Content != "**Ogen 1.4.1** is out" || len(posts.columns) != 1 {
		t.Fatalf("content = %q, writes = %v", post.Content, posts.columns)
	}
	if len(posts.versions) != 2 || posts.versions[0].Content != "**Ogen 1.4** is out" || posts.versions[1].Note != NoteLiveEdited {
		t.Fatalf("versions = %+v", posts.versions)
	}
}

func TestEditRefusals(t *testing.T) {
	cases := map[string]struct {
		post    func() *models.Post
		content string
		zernio  error
		want    error
	}{
		"unchanged":        {post: livePost, content: "**Ogen 1.4** is out", want: ErrUnchanged},
		"zernio unchanged": {post: livePost, content: "Ogen 1.4 is out", zernio: zernio.ErrNotModified, want: ErrUnchanged},
		"empty":            {post: livePost, content: "  ", want: ErrEmpty},
		"draft": {post: func() *models.Post {
			p := livePost()
			p.Status = models.PostStatusDraft
			return p
		}, content: "x", want: ErrNotLive},
		"not telegram": {post: func() *models.Post {
			p := livePost()
			p.Platform.ZernioID, p.Platform.LiveEditSupported = "linkedin", false
			return p
		}, content: "x", want: ErrUnsupported},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			svc, z, _ := newService()
			z.editErr = tc.zernio
			if err := svc.Edit(t.Context(), tc.post(), tc.content); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestEditCaptionLimit(t *testing.T) {
	svc, z, _ := newService()
	post := livePost()
	post.PlatformPostType = "image-post"
	var tooLong *TooLongError
	if err := svc.Edit(t.Context(), post, "eleven char"); !errors.As(err, &tooLong) || tooLong.Limit != 10 {
		t.Fatalf("err = %v, want the 10-character caption limit", err)
	}
	if len(z.edited) != 0 {
		t.Fatal("an over-limit edit must not reach Zernio")
	}
}

func TestUnpublish(t *testing.T) {
	svc, z, posts := newService()
	post := livePost()
	if err := svc.Unpublish(t.Context(), post); err != nil {
		t.Fatal(err)
	}
	if len(z.unpublished) != 1 || z.unpublished[0] != "zp-1|telegram|acc-1" {
		t.Fatalf("unpublished = %v", z.unpublished)
	}
	if post.UnpublishedAt == nil || !post.UnpublishedAt.Equal(now) || len(posts.columns) != 1 {
		t.Fatalf("unpublished_at = %v, writes = %v", post.UnpublishedAt, posts.columns)
	}
	if err := svc.Unpublish(t.Context(), post); !errors.Is(err, ErrAlreadyUnpublished) {
		t.Fatalf("second unpublish err = %v", err)
	}
}

func TestUnpublishAfterWindow(t *testing.T) {
	svc, z, _ := newService()
	post := livePost()
	old := now.Add(-49 * time.Hour)
	post.PublishedAt = &old
	if err := svc.Unpublish(t.Context(), post); !errors.Is(err, ErrWindowPassed) {
		t.Fatalf("err = %v, want ErrWindowPassed", err)
	}
	if len(z.unpublished) != 0 {
		t.Fatal("a late unpublish must not reach Zernio")
	}
}

func TestEditMovedOn(t *testing.T) {
	svc, z, posts := newService()
	posts.movedOn = true
	if err := svc.Edit(t.Context(), livePost(), "new text"); !errors.Is(err, ErrMovedOn) {
		t.Fatalf("err = %v, want ErrMovedOn", err)
	}
	if len(z.edited) != 0 || len(posts.versions) != 0 {
		t.Fatalf("edited = %v, versions = %d; a post no longer live must not be touched", z.edited, len(posts.versions))
	}
}

// An edit compares with the text stored now, not the copy the caller loaded:
// a second edit to the same new text, made after the first saved, is a no-op.
func TestEditComparesWithStoredText(t *testing.T) {
	svc, z, posts := newService()
	stale := livePost()
	posts.stored.Content = "already the new text"
	if err := svc.Edit(t.Context(), stale, "already the new text"); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("err = %v, want ErrUnchanged", err)
	}
	if len(z.edited) != 0 {
		t.Fatal("an unchanged edit must not reach Zernio")
	}
}

// The old text is saved before Telegram changes, in the same transaction as
// the new text; a failed Telegram edit keeps neither.
func TestEditVersionsInTheChange(t *testing.T) {
	svc, z, posts := newService()
	z.editErr = errors.New("telegram down")
	if err := svc.Edit(t.Context(), livePost(), "new text"); err == nil {
		t.Fatal("want the Telegram error")
	}
	if len(posts.versions) != 0 || posts.stored.Content != livePost().Content {
		t.Fatalf("versions = %d, content = %q; a failed edit must keep neither", len(posts.versions), posts.stored.Content)
	}
}
