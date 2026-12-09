package liveedit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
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
	stored  *models.Post
	columns [][]string
	movedOn bool
}

func (f *fakePosts) LockLive(ctx context.Context, _, _ string, fn func(context.Context, *models.Post, func(...string) error) error) (bool, error) {
	if f.movedOn {
		return false, nil
	}
	cur := *f.stored
	err := fn(ctx, &cur, func(columns ...string) error {
		f.columns = append(f.columns, columns)
		*f.stored = cur
		return nil
	})
	return true, err
}

type fakeVersions struct{ saved []models.PostVersion }

func (f *fakeVersions) CreateNext(_ context.Context, v *models.PostVersion) error {
	f.saved = append(f.saved, *v)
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

func newService() (*Service, *fakeZernio, *fakePosts, *fakeVersions) {
	z, p, v := &fakeZernio{}, &fakePosts{stored: livePost()}, &fakeVersions{}
	return &Service{Zernio: z, Posts: p, Versions: v, Now: func() time.Time { return now }}, z, p, v
}

func TestEdit(t *testing.T) {
	svc, z, posts, versions := newService()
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
	if len(versions.saved) != 2 || versions.saved[0].Content != "**Ogen 1.4** is out" || versions.saved[1].Note != NoteLiveEdited {
		t.Fatalf("versions = %+v", versions.saved)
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
			svc, z, _, _ := newService()
			z.editErr = tc.zernio
			if err := svc.Edit(t.Context(), tc.post(), tc.content); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestEditCaptionLimit(t *testing.T) {
	svc, z, _, _ := newService()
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
	svc, z, posts, _ := newService()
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
	svc, z, _, _ := newService()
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
	svc, z, posts, versions := newService()
	posts.movedOn = true
	if err := svc.Edit(t.Context(), livePost(), "new text"); !errors.Is(err, ErrMovedOn) {
		t.Fatalf("err = %v, want ErrMovedOn", err)
	}
	if len(z.edited) != 0 || len(versions.saved) != 0 {
		t.Fatalf("edited = %v, versions = %d; a post no longer live must not be touched", z.edited, len(versions.saved))
	}
}

// An edit compares with the text stored now, not the copy the caller loaded:
// a second edit to the same new text, made after the first saved, is a no-op.
func TestEditComparesWithStoredText(t *testing.T) {
	svc, z, posts, _ := newService()
	stale := livePost()
	posts.stored.Content = "already the new text"
	if err := svc.Edit(t.Context(), stale, "already the new text"); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("err = %v, want ErrUnchanged", err)
	}
	if len(z.edited) != 0 {
		t.Fatal("an unchanged edit must not reach Zernio")
	}
}
