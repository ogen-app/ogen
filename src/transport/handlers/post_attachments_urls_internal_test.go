package handlers

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

// TestHydrateURLs covers CON-548: an attachment's original and its display
// copy are minted like a post's cover — public STORAGE_PUBLIC_URL links when
// the deployment serves public reads, presigned GETs otherwise. Presigned URLs
// can't be served from an R2 custom domain, so an attachment that ignored the
// flag kept the editor on the S3 API domain while covers moved off it.
func TestHydrateURLs(t *testing.T) {
	const key = "t/x/post-attachments/p1/a1.png"
	const thumb = "t/x/post-attachments/p1/a1.abc.thumb"
	newAtt := func() *models.PostAttachment {
		return &models.PostAttachment{S3Key: key, ThumbnailS3Key: thumb}
	}

	t.Run("public read serves public URLs", func(t *testing.T) {
		h := (&PostAttachmentsHandler{storage: decorateStubStorage{}}).WithPublicRead(true)
		att := newAtt()
		h.hydrateURLs(t.Context(), att)
		if att.PresignedURL != pubBase+key {
			t.Fatalf("presigned_url = %q, want public", att.PresignedURL)
		}
		if att.ThumbnailURL != pubBase+thumb {
			t.Fatalf("thumbnail_url = %q, want public", att.ThumbnailURL)
		}
	})

	t.Run("signs by default", func(t *testing.T) {
		h := &PostAttachmentsHandler{storage: decorateStubStorage{}}
		att := newAtt()
		h.hydrateURLs(t.Context(), att)
		if !strings.HasPrefix(att.PresignedURL, signBase+key+"?") {
			t.Fatalf("presigned_url = %q, want signed", att.PresignedURL)
		}
		if !strings.HasPrefix(att.ThumbnailURL, signBase+thumb+"?") {
			t.Fatalf("thumbnail_url = %q, want signed", att.ThumbnailURL)
		}
	})

	t.Run("a failed signature leaves only that URL empty", func(t *testing.T) {
		h := &PostAttachmentsHandler{storage: decorateStubStorage{failKey: thumb}}
		att := newAtt()
		h.hydrateURLs(t.Context(), att)
		if att.PresignedURL == "" {
			t.Fatal("presigned_url unset, want signed")
		}
		if att.ThumbnailURL != "" {
			t.Fatalf("thumbnail_url = %q, want empty on a presign failure", att.ThumbnailURL)
		}
	})

	t.Run("no storage, no thumbnail key: nothing minted", func(t *testing.T) {
		h := &PostAttachmentsHandler{}
		att := &models.PostAttachment{S3Key: key}
		h.hydrateURLs(t.Context(), att)
		if att.PresignedURL != "" || att.ThumbnailURL != "" {
			t.Fatalf("urls = %q, %q, want none without storage", att.PresignedURL, att.ThumbnailURL)
		}
	})
}
