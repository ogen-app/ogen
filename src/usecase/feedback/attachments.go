package feedback

import (
	"maps"
	"slices"

	"github.com/ogen-app/ogen/src/domain/models"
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

// AttachmentKind is how a content type shows, false when it isn't accepted.
func AttachmentKind(contentType string) (models.FeedbackAttachmentKind, bool) {
	k, ok := acceptedTypes[contentType]
	return k, ok
}
