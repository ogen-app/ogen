package draft_post

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

// A platform that publishes the title tells the writer its limit; others keep
// the internal title.
func TestResolvePlatformTitleLimit(t *testing.T) {
	repo := &fakePlatformRepo{platforms: []models.Platform{
		{ID: "pin", Name: "Pinterest", PostTypes: models.PostTypeMap{"image-post": "Image Pin"},
			TextConstraints: models.TextConstraints{MaxTitleChars: 100, RequiresTitle: true}},
		{ID: "yt", Name: "YouTube", PostTypes: models.PostTypeMap{"video": "Video"},
			TextConstraints: models.TextConstraints{MaxTitleChars: 100}},
	}}
	campaign := &models.Campaign{}
	pin, err := resolvePlatform(t.Context(), campaign, "pin", "image-post", repo)
	if err != nil || pin.TitleLimit != 100 {
		t.Errorf("pinterest: %+v %v", pin, err)
	}
	yt, err := resolvePlatform(t.Context(), campaign, "yt", "video", repo)
	if err != nil || yt.TitleLimit != 0 {
		t.Errorf("youtube: %+v %v", yt, err)
	}
}
