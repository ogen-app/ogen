package consistency

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestPromptDataNamesTheLanguage(t *testing.T) {
	c := &models.Campaign{Language: "de"}
	if got := briefPromptData(c).Language; got != "German (de)" {
		t.Errorf("brief language = %q", got)
	}
	if got := postsPromptData(c, nil).Language; got != "German (de)" {
		t.Errorf("posts language = %q", got)
	}
	if got := briefPromptData(&models.Campaign{}).Language; got != "" {
		t.Errorf("a campaign without a language renders %q, want none", got)
	}
}
