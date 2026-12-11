package queues_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
)

// prefixStorage records prefix deletes and fails the prefixes in failing.
type prefixStorage struct {
	fakeStorage
	deleted []string
	failing map[string]bool
}

func (s *prefixStorage) DeletePrefix(_ context.Context, prefix string) error {
	if s.failing[prefix] {
		return errors.New("storage unavailable")
	}
	s.deleted = append(s.deleted, prefix)
	return nil
}

func TestSweepDeletesAFeedbackUploadsWholeFolder(t *testing.T) {
	db := pgtest.MustDB()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("SET session_replication_role = replica"); err != nil {
		t.Fatalf("disable fks: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	expired := time.Now().Add(-3 * time.Hour)
	ctx := tenantctx.With(t.Context(), "t1")
	for _, u := range []*models.PendingUpload{
		// A finalize recorded its saved copy, then never finished.
		{ID: "fb-up", S3Key: "t/t1/feedback/fb-up/saved/a1/x.png", ExpiresAt: expired},
		{ID: "video-up", PostID: new("post-1"), S3Key: "t/t1/post-attachments/post-1/v.mp4", ExpiresAt: expired},
	} {
		if _, err := db.NewInsert().Model(u).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	store := &folderStorage{}
	p := &queues.SweepPendingUploadsProcessor{
		Repo:    repository.NewPendingUploadRepository(db),
		Storage: store,
		Config:  queues.PendingUploadSweepConfig{Live: true, Grace: 2 * time.Hour},
	}
	if err := p.Process(tenantctx.WithSystem(t.Context()), queues.SweepPendingUploadsTask{}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"t/t1/feedback/fb-up/"}; !slices.Equal(store.prefixes, want) {
		t.Errorf("prefixes = %v, want %v", store.prefixes, want)
	}
	if want := []string{"t/t1/post-attachments/post-1/v.mp4"}; !slices.Equal(store.keys, want) {
		t.Errorf("keys = %v, want %v", store.keys, want)
	}
}

// folderStorage records single and prefix deletes.
type folderStorage struct {
	fakeStorage
	keys, prefixes []string
}

func (s *folderStorage) Delete(_ context.Context, key string) error {
	s.keys = append(s.keys, key)
	return nil
}

func (s *folderStorage) DeletePrefix(_ context.Context, prefix string) error {
	s.prefixes = append(s.prefixes, prefix)
	return nil
}

func TestCleanupFeedbackAttachments(t *testing.T) {
	now := time.Now().UTC()
	db := pgtest.MustDB()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("SET session_replication_role = replica"); err != nil {
		t.Fatalf("disable fks: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := tenantctx.With(t.Context(), "t1")
	fb := &models.Feedback{ID: "fb1", AccountID: "a1", Type: models.FeedbackTypeBug, Source: models.FeedbackSourceForm,
		Message: "m", Status: models.FeedbackStatusNew, Details: models.JSONMap{}, Context: models.JSONMap{}}
	if _, err := db.NewInsert().Model(fb).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	day := 24 * time.Hour
	for _, a := range []struct {
		id      string
		bound   bool
		created time.Time
	}{
		{"old-sent", true, now.Add(-181 * day)},
		{"old-sent-failing", true, now.Add(-200 * day)},
		{"new-sent", true, now.Add(-10 * day)},
		{"old-unsent", false, now.Add(-25 * time.Hour)},
		{"new-unsent", false, now.Add(-time.Hour)},
	} {
		att := &models.FeedbackAttachment{ID: a.id, AccountID: "a1", Kind: models.FeedbackAttachmentImage,
			Name: "x.png", MimeType: "image/png", SizeBytes: 1, S3Key: "t/t1/feedback/" + a.id + "/x.png", CreatedAt: a.created}
		if a.bound {
			att.FeedbackID = new("fb1")
		}
		if _, err := db.NewInsert().Model(att).Exec(ctx); err != nil {
			t.Fatalf("seed %s: %v", a.id, err)
		}
	}

	store := &prefixStorage{failing: map[string]bool{"t/t1/feedback/old-sent-failing/": true}}
	p := &queues.CleanupFeedbackAttachmentsProcessor{
		Repo:    repository.NewFeedbackRepository(db),
		Storage: store,
		Now:     func() time.Time { return now },
	}
	if err := p.Process(t.Context(), queues.CleanupFeedbackAttachmentsTask{}); err != nil {
		t.Fatal(err)
	}

	slices.Sort(store.deleted)
	if want := []string{"t/t1/feedback/old-sent/", "t/t1/feedback/old-unsent/"}; !slices.Equal(store.deleted, want) {
		t.Errorf("deleted = %v, want %v", store.deleted, want)
	}
	var rows []models.FeedbackAttachment
	if err := db.NewSelect().Model(&rows).OrderExpr("fba.id").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	state := map[string]bool{}
	for _, r := range rows {
		state[r.ID] = r.PurgedAt != nil
	}
	want := map[string]bool{"old-sent": true, "old-sent-failing": false, "new-sent": false, "new-unsent": false}
	if len(state) != len(want) {
		t.Errorf("rows = %v, want %v", state, want)
	}
	for id, purged := range want {
		if got, ok := state[id]; !ok || got != purged {
			t.Errorf("%s: purged %v (present %v), want purged %v", id, got, ok, purged)
		}
	}

	// A second tick has nothing left but the failing one.
	store.deleted = nil
	if err := p.Process(t.Context(), queues.CleanupFeedbackAttachmentsTask{}); err != nil {
		t.Fatal(err)
	}
	if len(store.deleted) != 0 {
		t.Errorf("second tick deleted %v", store.deleted)
	}
}
