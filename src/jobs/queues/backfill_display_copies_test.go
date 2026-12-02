package queues

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
	imageclient "github.com/ogen-app/ogen/src/transport/grpc/client/image"
	"github.com/ogen-app/ogen/src/usecase/displaycopy"
)

// copyStore records the display copies written and deleted. Presigned URLs
// carry the key, so the renderer can tell which object it is handed.
type copyStore struct {
	storage.Storage

	mu      sync.Mutex
	written map[string]bool
}

func (s *copyStore) PresignedGetURL(_ context.Context, key string, _ time.Duration) (string, error) {
	return "https://get/" + key, nil
}

func (s *copyStore) PresignedPutURL(_ context.Context, key, _ string, _ time.Duration) (string, error) {
	return "https://put/" + key, nil
}

func (s *copyStore) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.written, key)
	return nil
}

func (s *copyStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written[key]
}

// copiesOf lists the stored copies of attachment id.
func (s *copyStore) copiesOf(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.written {
		if strings.HasPrefix(k, "t/default/post-attachments/post-1/"+id+".") {
			keys = append(keys, k)
		}
	}
	return keys
}

// copyRenderer writes the copy into its store. A source containing "broken"
// fails after writing; during runs before returning, as a concurrent request
// would.
type copyRenderer struct {
	store  *copyStore
	during func(src string)
}

func (r *copyRenderer) RenderPreview(_ context.Context, opts imageclient.RenderPreviewOptions) (*imageclient.RenderPreviewResult, error) {
	src := strings.TrimPrefix(opts.SourceURL, "https://get/")
	r.store.mu.Lock()
	r.store.written[strings.TrimPrefix(opts.DestPutURL, "https://put/")] = true
	r.store.mu.Unlock()
	if strings.Contains(src, "broken") {
		return nil, errors.New("not a readable image") // after a partial write
	}
	if r.during != nil {
		r.during(src)
	}
	return &imageclient.RenderPreviewResult{Mime: "image/jpeg", Width: 800, Height: 600, SizeBytes: 100}, nil
}

// seedImage inserts an image attachment of the default tenant, with foreign
// keys off so it needs no post behind it.
func seedImage(t *testing.T, db *bun.DB, id, mime string, w, h int, created time.Time) {
	t.Helper()
	ctx := tenantctx.With(t.Context(), models.DefaultTenantID)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, "SET session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "SET session_replication_role = origin") }()
	_, err = conn.NewInsert().Model(&models.PostAttachment{
		ID: id, PostID: "post-1", Position: int(created.Unix() % 1000), MimeType: mime, SizeBytes: 1000,
		Width: w, Height: h, ChecksumSHA256: id, S3Key: "t/default/post-attachments/post-1/" + id + ".img",
		CreatedBy: "user-1", CreatedAt: created,
	}).Exec(ctx)
	if err != nil {
		t.Fatal(err)
	}
}

func thumbKeyOf(t *testing.T, db *bun.DB, id string) string {
	t.Helper()
	var key string
	if err := db.NewRaw(`SELECT COALESCE(thumbnail_s3_key, '') FROM post_attachments WHERE id = ?`, id).Scan(t.Context(), &key); err != nil {
		t.Fatalf("read %s: %v", id, err)
	}
	return key
}

func TestBackfillDisplayCopies(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := tenantctx.WithSystem(t.Context())
	base := time.Now().Add(-time.Hour)

	seedImage(t, db, "big", "image/jpeg", 4000, 3000, base)
	seedImage(t, db, "small", "image/png", 600, 400, base.Add(time.Second))
	seedImage(t, db, "heic", "image/heic", 600, 400, base.Add(2*time.Second))
	seedImage(t, db, "broken", "image/png", 1200, 900, base.Add(3*time.Second))
	seedImage(t, db, "gone", "image/png", 1200, 900, base.Add(4*time.Second))
	seedImage(t, db, "pdf", "application/pdf", 0, 0, base.Add(5*time.Second))

	store := &copyStore{written: map[string]bool{}}
	renderer := &copyRenderer{store: store, during: func(src string) {
		// The attachment is deleted while its copy renders.
		if strings.Contains(src, "/gone.") {
			if _, err := db.NewRaw(`DELETE FROM post_attachments WHERE id = 'gone'`).Exec(t.Context()); err != nil {
				t.Errorf("delete gone: %v", err)
			}
		}
	}}
	deps := DisplayCopyDeps{Repo: repository.NewDisplayCopyRepository(db), Service: displaycopy.New(store, renderer)}

	if err := backfillDisplayCopies(ctx, deps); err != nil {
		t.Fatalf("backfill: %v", err)
	}

	for _, id := range []string{"big", "heic"} {
		got := thumbKeyOf(t, db, id)
		if !strings.HasPrefix(got, "t/default/post-attachments/post-1/"+id+".") || !strings.HasSuffix(got, ".thumb") {
			t.Errorf("%s thumbnail_s3_key = %q, want a copy under the attachment's own key", id, got)
		}
		if !store.has(got) {
			t.Errorf("%s copy not in storage", id)
		}
	}
	if got := thumbKeyOf(t, db, "small"); got != "" {
		t.Errorf("a small drawable image got a copy: %q", got)
	}
	if got := thumbKeyOf(t, db, "broken"); got != "" {
		t.Errorf("a failed render recorded a copy: %q", got)
	}
	if len(store.copiesOf("broken")) > 0 {
		t.Error("a failed render left its copy behind")
	}
	if len(store.copiesOf("gone")) > 0 {
		t.Error("the copy of an attachment deleted mid-render was kept")
	}

	// The broken image is retried until it has failed displayCopyMaxFailures
	// times, then left alone.
	for range displayCopyMaxFailures {
		if err := backfillDisplayCopies(ctx, deps); err != nil {
			t.Fatalf("backfill: %v", err)
		}
	}
	var failures int
	if err := db.NewRaw(`SELECT display_copy_failures FROM post_attachments WHERE id = 'broken'`).Scan(t.Context(), &failures); err != nil {
		t.Fatal(err)
	}
	if failures != displayCopyMaxFailures {
		t.Errorf("broken failures = %d, want %d", failures, displayCopyMaxFailures)
	}
	left, err := deps.Repo.ListDisplayCopyBacklog(ctx, displaycopy.MaxLongEdge, displayCopyMaxFailures, displayCopyBatch)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Errorf("backlog after the backfill = %d attachments, want none", len(left))
	}
}

// TestBackfillDisplayCopyKeepsARecordedCopy: an attachment that got a copy
// while its render ran keeps it, and the render's own copy is dropped.
func TestBackfillDisplayCopyKeepsARecordedCopy(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := tenantctx.WithSystem(t.Context())
	seedImage(t, db, "raced", "image/jpeg", 4000, 3000, time.Now())

	store := &copyStore{written: map[string]bool{}}
	renderer := &copyRenderer{store: store, during: func(string) {
		if _, err := db.NewRaw(`UPDATE post_attachments SET thumbnail_s3_key = 'other.thumb' WHERE id = 'raced'`).Exec(t.Context()); err != nil {
			t.Errorf("set other copy: %v", err)
		}
	}}
	deps := DisplayCopyDeps{Repo: repository.NewDisplayCopyRepository(db), Service: displaycopy.New(store, renderer)}
	if err := backfillDisplayCopies(ctx, deps); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if got := thumbKeyOf(t, db, "raced"); got != "other.thumb" {
		t.Errorf("thumbnail_s3_key = %q, want the copy recorded meanwhile", got)
	}
	if len(store.copiesOf("raced")) > 0 {
		t.Error("the unrecorded copy was kept")
	}
}
