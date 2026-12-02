// Package displaycopy makes the small copy of a post image attachment that
// the calendar, post cards and editor draw instead of the full-size original.
// The copy is a resize only (no crop), stored in the attachment's
// thumbnail_s3_key, so cover_url and thumbnail_url point to it. The original
// is untouched and is still what gets published.
package displaycopy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/storage"
	imageclient "github.com/ogen-app/ogen/src/transport/grpc/client/image"
)

const (
	// MaxLongEdge caps the copy's longer side, in px.
	MaxLongEdge = 800

	// renderTimeout caps one render, so a slow image-service never holds an
	// upload for long.
	renderTimeout = 30 * time.Second

	// discardTimeout caps deleting a copy no attachment recorded.
	discardTimeout = 5 * time.Second

	// transferTTL is how long image-service has to read the original and
	// write the copy through their presigned URLs.
	transferTTL = 15 * time.Minute
)

// Renderer writes a scaled still JPEG/PNG copy of a stored image. Implemented
// by *imageclient.Client.
type Renderer interface {
	RenderPreview(ctx context.Context, opts imageclient.RenderPreviewOptions) (*imageclient.RenderPreviewResult, error)
}

// Service renders display copies. A nil *Service renders nothing.
type Service struct {
	store    storage.Storage
	renderer Renderer
}

// New returns a Service, or nil when storage or the renderer is not wired.
func New(store storage.Storage, renderer Renderer) *Service {
	if store == nil || renderer == nil {
		return nil
	}
	return &Service{store: store, renderer: renderer}
}

// Needed reports whether att needs a display copy: an image larger than
// MaxLongEdge on the long edge (or of unknown size), or one a browser can't
// draw (HEIC, AVIF, TIFF, BMP), which the copy also makes drawable. A small
// drawable image is its own display copy.
func Needed(att *models.PostAttachment) bool {
	if !strings.HasPrefix(att.MimeType, "image/") {
		return false
	}
	if platforms.AttachmentKind(att.MimeType) != platforms.KindImage {
		return true
	}
	return att.Width <= 0 || att.Height <= 0 || max(att.Width, att.Height) > MaxLongEdge
}

// newKey is where one render of att's display copy is stored, under the
// tenant in ctx. Each render gets its own key, so a render that fails or loses
// a race only ever deletes its own object, never a copy another one recorded.
// The format (JPEG or PNG) is image-service's choice, so the key has no
// extension.
func newKey(ctx context.Context, att *models.PostAttachment) (string, error) {
	nonce, err := models.NewID()
	if err != nil {
		return "", err
	}
	return storage.TenantKey(ctx, "post-attachments/"+att.PostID+"/"+att.ID+"."+nonce+".thumb"), nil
}

var tracer = otel.Tracer("ogen/displaycopy")

// Render has image-service write att's display copy from att.S3Key and
// returns the copy's key. Nothing is recorded on att; on failure any partial
// copy is deleted.
func (s *Service) Render(ctx context.Context, att *models.PostAttachment) (string, error) {
	if s == nil {
		return "", errors.New("displaycopy: not configured")
	}
	ctx, span := tracer.Start(ctx, "displaycopy.render", trace.WithAttributes(
		attribute.String("mime_type", att.MimeType),
		attribute.Int("source.width", att.Width),
		attribute.Int("source.height", att.Height),
	))
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, renderTimeout)
	defer cancel()

	key, err := newKey(ctx, att)
	if err != nil {
		return "", err
	}
	res, err := s.render(ctx, att.S3Key, key)
	if err != nil {
		_ = s.Discard(ctx, key)
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return "", err
	}
	span.SetAttributes(
		attribute.Int("copy.width", res.Width),
		attribute.Int("copy.height", res.Height),
		attribute.Int64("bytes_saved", att.SizeBytes-res.SizeBytes),
	)
	return key, nil
}

// Discard deletes a copy Render wrote that no attachment ended up recording.
// It runs on its own short deadline, detached from ctx's, so a caller whose
// time ran out still cleans up and a stalled delete never holds it for long.
func (s *Service) Discard(ctx context.Context, key string) error {
	if s == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discardTimeout)
	defer cancel()
	return s.store.Delete(ctx, key)
}

func (s *Service) render(ctx context.Context, srcKey, destKey string) (*imageclient.RenderPreviewResult, error) {
	getURL, err := s.store.PresignedGetURL(ctx, srcKey, transferTTL)
	if err != nil {
		return nil, fmt.Errorf("displaycopy: presign get: %w", err)
	}
	putURL, err := s.store.PresignedPutURL(ctx, destKey, "", transferTTL)
	if err != nil {
		return nil, fmt.Errorf("displaycopy: presign put: %w", err)
	}
	res, err := s.renderer.RenderPreview(ctx, imageclient.RenderPreviewOptions{
		SourceURL: getURL, DestPutURL: putURL, MaxLongEdge: MaxLongEdge,
	})
	if err != nil {
		return nil, fmt.Errorf("displaycopy: %w", err)
	}
	return res, nil
}
