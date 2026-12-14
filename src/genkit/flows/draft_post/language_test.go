package draft_post

import (
	"strings"
	"testing"
	"text/template"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestRenderPrompts_LanguageRule(t *testing.T) {
	tmpl := template.Must(template.ParseFS(promptFS, "prompts/draft_post.tmpl"))
	cfg := DraftPostFlowConfig{systemTmpl: tmpl.Lookup("system"), contextTmpl: tmpl.Lookup("context")}
	for code, want := range map[string]string{"de": "Write all content in German (de).", "": "Write all content in English (en)."} {
		sink := &draftSink{campaign: &models.Campaign{Language: code}, platform: resolvedPlatform{Name: "LinkedIn"}, dates: []string{""}}
		system, _, err := renderPrompts(cfg, sink.promptData(DraftPostRequest{Instruction: "write this in French"}))
		if err != nil {
			t.Fatal(err)
		}
		rule := strings.Index(system, want)
		steer := strings.Index(system, "write this in French")
		if rule < 0 || steer < 0 || rule > steer {
			t.Errorf("language %q: the rule must come before the instruction:\n%s", code, system)
		}
	}
}
