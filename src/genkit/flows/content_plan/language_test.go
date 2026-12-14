package content_plan

import (
	"strings"
	"testing"
	"text/template"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/flowkit"
)

func TestSystemPromptCarriesLanguageRule(t *testing.T) {
	raw, err := promptFS.ReadFile("prompts/content_plan.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	tmpl := template.Must(template.New("content_plan").Parse(string(raw))).Lookup("system")
	for code, want := range map[string]string{"de": "Write all content in German (de).", "": "Write all content in English (en)."} {
		got, err := flowkit.RenderTemplate(tmpl, contentPlanTemplateData{LanguageRule: flowkit.LanguageRule(code)})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, want) {
			t.Errorf("language %q: system prompt lacks %q", code, want)
		}
	}
}

func TestPlanLanguage(t *testing.T) {
	if got := planLanguage(&models.Campaign{Language: "de"}); got != "de" {
		t.Errorf("planLanguage(de) = %q", got)
	}
	if got := planLanguage(&models.Campaign{}); got != "en" {
		t.Errorf("a campaign without a language reports %q, want the default the writer used", got)
	}
}

func TestWithLanguage(t *testing.T) {
	c := &models.Campaign{Language: "de"}
	if got := withLanguage(c, ""); got != c {
		t.Error("no override should keep the loaded campaign")
	}
	if got := withLanguage(c, "de"); got != c {
		t.Error("an override equal to the campaign's should keep the loaded campaign")
	}
	got := withLanguage(c, "fr")
	if got == c || got.Language != "fr" {
		t.Errorf("override: got %+v", got)
	}
	if c.Language != "de" {
		t.Errorf("override changed the loaded campaign to %q", c.Language)
	}
}
