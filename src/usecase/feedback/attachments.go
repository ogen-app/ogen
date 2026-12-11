package feedback

import (
	"context"
	"maps"
	"slices"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/storage"
)

// MaxFileBytes caps one attached file.
const MaxFileBytes = 10 << 20

// acceptedTypes maps each content type a user can attach to how it shows.
// SVG is refused, as for every image upload.
var acceptedTypes = map[string]models.FeedbackAttachmentKind{
	"image/png":       models.FeedbackAttachmentImage,
	"image/jpeg":      models.FeedbackAttachmentImage,
	"image/gif":       models.FeedbackAttachmentImage,
	"image/webp":      models.FeedbackAttachmentImage,
	"video/mp4":       models.FeedbackAttachmentVideo,
	"video/quicktime": models.FeedbackAttachmentVideo,
	"application/pdf": models.FeedbackAttachmentFile,
}

// AcceptedTypes lists the content types a user can attach, sorted.
func AcceptedTypes() []string { return slices.Sorted(maps.Keys(acceptedTypes)) }

// KeyPrefix is the storage folder of one attachment in the tenant in ctx: the
// upload and its copy without metadata live in it, and retention deletes it
// whole.
func KeyPrefix(ctx context.Context, attachmentID string) string {
	return storage.TenantKey(ctx, "feedback/"+attachmentID+"/")
}

// AttachmentKind is how a content type shows, false when it isn't accepted.
func AttachmentKind(contentType string) (models.FeedbackAttachmentKind, bool) {
	k, ok := acceptedTypes[contentType]
	return k, ok
}
