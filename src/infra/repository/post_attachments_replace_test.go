package repository_test

import (
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestReplaceAttachment(t *testing.T) {
	db := openMigratedDB(t)
	repo := repository.NewPostAttachmentRepository(db)
	ctx := tenantCtx()

	seedPost(t, db, "post-r", "", "", time.Now().UTC())
	setStatus := func(s models.PostStatus) {
		t.Helper()
		if _, err := db.NewUpdate().Model((*models.Post)(nil)).Set("status = ?", s).Where("id = ?", "post-r").Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	setStatus(models.PostStatusDraft)

	for _, id := range []string{"a1", "a2"} {
		if err := repo.CreateAtNextPosition(ctx, &models.PostAttachment{
			ID: id, PostID: "post-r", MimeType: "image/jpeg", SizeBytes: 1, ChecksumSHA256: id, S3Key: "k-" + id, CreatedBy: "user-1",
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Alt text saved while the crop was being prepared.
	if err := repo.Patch(ctx, "a2", repository.AttachmentPatch{AltText: new("A bowl of pasta")}); err != nil {
		t.Fatal(err)
	}

	cropped := &models.PostAttachment{ID: "a2c", PostID: "post-r", MimeType: "image/jpeg", SizeBytes: 2,
		ChecksumSHA256: "c", S3Key: "k-a2c", CreatedBy: "user-1", AltText: "stale"}
	if err := repo.Replace(ctx, "a2", cropped); err != nil {
		t.Fatalf("replace: %v", err)
	}
	got, err := repo.GetByID(ctx, "a2c")
	if err != nil {
		t.Fatal(err)
	}
	if got.Position != 1 || got.AltText != "A bowl of pasta" || !got.AltTextEditedByUser {
		t.Errorf("replacement = position %d, alt %q (edited %v)", got.Position, got.AltText, got.AltTextEditedByUser)
	}
	if _, err := repo.GetByID(ctx, "a2"); err == nil {
		t.Error("the old attachment is still there")
	}

	// A post submitted meanwhile keeps its attachments.
	setStatus(models.PostStatusScheduled)
	again := &models.PostAttachment{ID: "a1c", PostID: "post-r", MimeType: "image/jpeg", SizeBytes: 1,
		ChecksumSHA256: "d", S3Key: "k-a1c", CreatedBy: "user-1"}
	if err := repo.Replace(ctx, "a1", again); !errors.Is(err, repository.ErrPostSubmitted) {
		t.Errorf("replace on a scheduled post: %v", err)
	}
	if _, err := repo.GetByID(ctx, "a1"); err != nil {
		t.Errorf("the scheduled post lost its attachment: %v", err)
	}
}
