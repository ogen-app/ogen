package post_assistant

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestTelegramAdaptRules(t *testing.T) {
	p := &models.Platform{ZernioID: "telegram", TextConstraints: models.TextConstraints{
		MaxContentChars: 4096, PerPostType: map[string]int{"image-post": 1024, "album": 1024, "video": 1024},
	}}
	text := telegramAdaptRules(p, &models.Post{PlatformPostType: "text-post"})
	for _, want := range []string{"Drop hashtags", "bold lead line", "4096 characters"} {
		if !strings.Contains(text, want) {
			t.Errorf("text-post rules miss %q: %s", want, text)
		}
	}
	if media := telegramAdaptRules(p, &models.Post{PlatformPostType: "carousel"}); !strings.Contains(media, "1024 characters") {
		t.Errorf("media rules = %s, want the caption limit", media)
	}
}
