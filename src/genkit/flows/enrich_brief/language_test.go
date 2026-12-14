package enrich_brief

import (
	"strings"
	"testing"
)

func TestAssembleContext_LanguageRuleBeforeInstruction(t *testing.T) {
	for code, want := range map[string]string{"de": "Write all content in German (de).", "": "Write all content in English (en)."} {
		c := retentionCampaign()
		c.Language = code
		bctx := render(t, c, "Write it in French.", EnrichBriefRepos{})
		rule := strings.Index(bctx.ContextBlock, want)
		steer := strings.Index(bctx.ContextBlock, "Write it in French.")
		if rule < 0 || steer < 0 || rule > steer {
			t.Errorf("language %q: the rule must come before the instruction:\n%s", code, bctx.ContextBlock)
		}
	}
}
