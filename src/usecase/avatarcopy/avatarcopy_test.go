package avatarcopy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/netguard"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	imageclient "github.com/ogen-app/ogen/src/transport/grpc/client/image"
)

// A PNG header is enough for http.DetectContentType to call it an image.
var pngBytes = []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 32))

type fakeRepo struct {
	backlog  []models.SocialAccount
	lostRace bool // SetAvatarCopy reports the link changed
	set      map[string]string
	failures []string
}

func (r *fakeRepo) ListAvatarBacklog(context.Context, int, int) ([]models.SocialAccount, error) {
	return r.backlog, nil
}

func (r *fakeRepo) SetAvatarCopy(_ context.Context, id, _, key string) (bool, error) {
	if r.lostRace {
		return false, nil
	}
	if r.set == nil {
		r.set = map[string]string{}
	}
	r.set[id] = key
	return true, nil
}

func (r *fakeRepo) RecordAvatarCopyFailure(_ context.Context, id, _ string) error {
	r.failures = append(r.failures, id)
	return nil
}

// fakeStore keeps the keys of the objects it holds. The embedded Storage is
// nil, so any call the copier should not make panics.
type fakeStore struct {
	storage.Storage
	objects map[string]bool
}

func (s *fakeStore) Upload(_ context.Context, key string, r io.Reader, _ int64, _ string) (string, error) {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return "", err
	}
	s.objects[key] = true
	return "", nil
}

func (s *fakeStore) Delete(_ context.Context, key string) error {
	delete(s.objects, key)
	return nil
}

func (s *fakeStore) PresignedGetURL(_ context.Context, key string, _ time.Duration) (string, error) {
	return "get:" + key, nil
}

func (s *fakeStore) PresignedPutURL(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return "put:" + key, nil
}

// fakeRenderer "writes" the copy into the store it was handed the put URL for.
type fakeRenderer struct {
	store *fakeStore
	err   error
	opts  imageclient.RenderPreviewOptions
}

func (r *fakeRenderer) RenderPreview(_ context.Context, opts imageclient.RenderPreviewOptions) (*imageclient.RenderPreviewResult, error) {
	r.opts = opts
	if r.err != nil {
		return nil, r.err
	}
	r.store.objects[strings.TrimPrefix(opts.DestPutURL, "put:")] = true
	return &imageclient.RenderPreviewResult{}, nil
}

type fakeFetcher struct {
	data  []byte
	err   error
	calls []string
}

func (f *fakeFetcher) Fetch(_ context.Context, rawURL string) ([]byte, string, error) {
	f.calls = append(f.calls, rawURL)
	return f.data, "image/png", f.err
}

type rig struct {
	svc      *Service
	repo     *fakeRepo
	store    *fakeStore
	renderer *fakeRenderer
	fetcher  *fakeFetcher
}

func newRig(accounts ...models.SocialAccount) *rig {
	store := &fakeStore{objects: map[string]bool{}}
	r := &rig{
		repo:     &fakeRepo{backlog: accounts},
		store:    store,
		renderer: &fakeRenderer{store: store},
		fetcher:  &fakeFetcher{data: pngBytes},
	}
	r.svc = &Service{repo: r.repo, store: store, renderer: r.renderer, fetcher: r.fetcher}
	return r
}

func (r *rig) keys() []string {
	var keys []string
	for k := range r.store.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func account(id, link, oldKey string) models.SocialAccount {
	return models.SocialAccount{ID: id, Platform: "linkedin", SourceAvatarURL: link, AvatarKey: oldKey}
}

func TestCopyPendingRecordsACopyAndDropsTheOneItReplaces(t *testing.T) {
	ctx := tenantctx.With(t.Context(), "t1")
	r := newRig(account("acc1", "https://media.licdn.com/new.jpg", "t/t1/social-accounts/acc1/avatar.old"))
	r.store.objects["t/t1/social-accounts/acc1/avatar.old"] = true

	if err := r.svc.CopyPending(ctx); err != nil {
		t.Fatalf("CopyPending: %v", err)
	}
	if !slices.Equal(r.fetcher.calls, []string{"https://media.licdn.com/new.jpg"}) {
		t.Fatalf("fetched %v", r.fetcher.calls)
	}
	key := r.repo.set["acc1"]
	if !strings.HasPrefix(key, "t/t1/social-accounts/acc1/avatar.") || strings.HasSuffix(key, ".src") {
		t.Fatalf("recorded key %q, want a tenant-scoped avatar key", key)
	}
	if r.renderer.opts.MaxLongEdge != MaxLongEdge || r.renderer.opts.SourceURL != "get:"+key+".src" {
		t.Fatalf("render opts %+v", r.renderer.opts)
	}
	// Only the new copy is left: the staged download and the old copy are gone.
	if got := r.keys(); !slices.Equal(got, []string{key}) {
		t.Fatalf("stored objects %v, want only %s", got, key)
	}
	if len(r.repo.failures) != 0 {
		t.Fatalf("failures %v", r.repo.failures)
	}
}

func TestCopyPendingCountsAFailedCopyAndLeavesNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		link    string
		fetch   error
		data    []byte
		render  error
		fetched bool
	}{
		{name: "expired link", link: "https://media.licdn.com/x.jpg", fetch: errors.New("avatarcopy: download: status 403"), fetched: true},
		{name: "not an image", link: "https://media.licdn.com/x.jpg", data: []byte("<html>nope</html>"), fetched: true},
		{name: "render fails", link: "https://media.licdn.com/x.jpg", data: pngBytes, render: errors.New("bad image"), fetched: true},
		{name: "not http", link: "file:///etc/passwd"},
		{name: "relative", link: "/x.jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(account("acc1", tc.link, ""))
			r.fetcher.data, r.fetcher.err = tc.data, tc.fetch
			r.renderer.err = tc.render

			if err := r.svc.CopyPending(t.Context()); err != nil {
				t.Fatalf("CopyPending: %v", err)
			}
			if !slices.Equal(r.repo.failures, []string{"acc1"}) {
				t.Fatalf("failures %v, want [acc1]", r.repo.failures)
			}
			if len(r.repo.set) != 0 {
				t.Fatalf("recorded %v, want nothing", r.repo.set)
			}
			if got := r.keys(); len(got) != 0 {
				t.Fatalf("left objects %v", got)
			}
			if fetched := len(r.fetcher.calls) > 0; fetched != tc.fetched {
				t.Fatalf("fetched = %v, want %v", fetched, tc.fetched)
			}
		})
	}
}

func TestCopyPendingDropsACopyWhoseLinkChangedMeanwhile(t *testing.T) {
	r := newRig(account("acc1", "https://media.licdn.com/a.jpg", "old"))
	r.store.objects["old"] = true
	r.repo.lostRace = true

	if err := r.svc.CopyPending(t.Context()); err != nil {
		t.Fatalf("CopyPending: %v", err)
	}
	// The copy it made is dropped; the recorded one stays until a copy of the
	// new link replaces it.
	if got := r.keys(); !slices.Equal(got, []string{"old"}) {
		t.Fatalf("stored objects %v, want [old]", got)
	}
	if len(r.repo.failures) != 0 {
		t.Fatalf("a lost race is not a failure: %v", r.repo.failures)
	}
}

func TestNilServiceCopiesNothing(t *testing.T) {
	if New(nil, nil, nil) != nil {
		t.Fatal("New without deps = non-nil")
	}
	var s *Service
	if err := s.CopyPending(t.Context()); err != nil {
		t.Fatalf("nil CopyPending: %v", err)
	}
}

// The link comes from a third party, so the download refuses private
// addresses: a link to the internal network is never fetched.
func TestDownloadRefusesPrivateAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(pngBytes)
	}))
	defer srv.Close()
	svc := New(&fakeRepo{}, &fakeStore{objects: map[string]bool{}}, &fakeRenderer{})
	if _, _, err := svc.fetcher.Fetch(t.Context(), srv.URL); !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("fetch of %s: err = %v, want netguard.ErrBlocked", srv.URL, err)
	}
}
