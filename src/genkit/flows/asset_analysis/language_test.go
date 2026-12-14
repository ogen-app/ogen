package asset_analysis

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/genkit/flows/internal/flowkit"
)

func TestLensLanguageRule(t *testing.T) {
	tpl, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	render := func(l Lens) string {
		t.Helper()
		out, err := flowkit.RenderTemplate(tpl.lens, lensData{Lens: l, LanguageRule: languageRule(l)})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	de := render(Lens{Campaign: &CampaignBrief{Name: "Launch", Language: "de"}})
	if !strings.Contains(de, "Write all content in German (de).") {
		t.Errorf("campaign lens is missing the German rule:\n%s", de)
	}
	unset := render(Lens{Campaign: &CampaignBrief{Name: "Launch"}})
	if !strings.Contains(unset, "Write all content in English (en).") {
		t.Errorf("campaign lens without a language should write English:\n%s", unset)
	}
	ws := render(Lens{WorkspaceName: "Acme"})
	if !strings.Contains(ws, "Write in the main language of the source.") || strings.Contains(ws, "Write all content in") {
		t.Errorf("workspace lens should keep the source's language:\n%s", ws)
	}
}

func TestMapSystemLanguageRule(t *testing.T) {
	tpl, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	withRule, err := flowkit.RenderTemplate(tpl.mapSystem, systemData{LanguageRule: languageRule(Lens{Campaign: &CampaignBrief{Language: "fr"}})})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withRule, "Write all content in French (fr).") {
		t.Errorf("map step of a campaign lens is missing the rule:\n%s", withRule)
	}
	without, err := flowkit.RenderTemplate(tpl.mapSystem, systemData{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(without, "Write all content in") {
		t.Errorf("map step of a workspace lens should carry no rule:\n%s", without)
	}
}
