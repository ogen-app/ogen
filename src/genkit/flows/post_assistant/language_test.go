package post_assistant

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/flowkit"
)

// The writer is told the campaign's language after the context; the planner,
// which reads only the context block, is not.
func TestWriterSystem_LanguageRule(t *testing.T) {
	p, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	actx := &assistantContext{ContextBlock: "## Campaign context", LanguageRule: flowkit.LanguageRule("de")}
	system := actx.writerSystem(p.writer)
	if !strings.HasPrefix(system, p.writer) || !strings.HasSuffix(system, "## Language\n"+flowkit.LanguageRule("de")) {
		t.Errorf("writer system prompt:\n%s", system)
	}
	if strings.Contains(actx.ContextBlock, "Write all content in") {
		t.Error("the context block the planner reads must not carry the writer's language rule")
	}
}

// A language change must bust the cached assistant context.
func TestContextFingerprint_Language(t *testing.T) {
	post := &models.Post{Content: "x"}
	de := contextFingerprint(post, &models.Campaign{Language: "de"}, nil)
	fr := contextFingerprint(post, &models.Campaign{Language: "fr"}, nil)
	if de == fr {
		t.Errorf("fingerprint must change with the campaign language: %q", de)
	}
}
