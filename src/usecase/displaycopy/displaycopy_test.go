package displaycopy

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestNeeded(t *testing.T) {
	for _, tc := range []struct {
		name string
		att  models.PostAttachment
		want bool
	}{
		{"large JPEG", models.PostAttachment{MimeType: "image/jpeg", Width: 4000, Height: 3000}, true},
		{"tall PNG", models.PostAttachment{MimeType: "image/png", Width: 600, Height: 1200}, true},
		{"PNG at the cap", models.PostAttachment{MimeType: "image/png", Width: 800, Height: 600}, false},
		{"small GIF", models.PostAttachment{MimeType: "image/gif", Width: 300, Height: 300}, false},
		{"small HEIC", models.PostAttachment{MimeType: "image/heic", Width: 600, Height: 400}, true},
		{"small TIFF", models.PostAttachment{MimeType: "image/tiff", Width: 100, Height: 100}, true},
		{"unknown size", models.PostAttachment{MimeType: "image/webp"}, true},
		{"PDF", models.PostAttachment{MimeType: "application/pdf", Width: 2000, Height: 3000}, false},
		{"video", models.PostAttachment{MimeType: "video/mp4", Width: 1920, Height: 1080}, false},
	} {
		if got := Needed(&tc.att); got != tc.want {
			t.Errorf("%s: Needed = %v, want %v", tc.name, got, tc.want)
		}
	}
}
