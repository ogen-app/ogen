package campaign_assistant

import (
	"context"
	"testing"

	"github.com/ogen-app/ogen/src/genkit/flows/content_plan"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
)

func TestLanguageOverride(t *testing.T) {
	for in, want := range map[string]string{"": "", "fr": "fr", "French": "fr", "de-AT": "de", "Klingon": ""} {
		if got := languageOverride(t.Context(), in); got != want {
			t.Errorf("languageOverride(%q) = %q, want %q", in, got, want)
		}
	}
}

// The language a request names reaches the engine as an override, and the
// language the engine wrote in is what the result reports.
func TestGeneratePosts_PassesTheLanguageOverride(t *testing.T) {
	for in, want := range map[string]string{"French": "fr", "": "", "Klingon": ""} {
		var got content_plan.GeneratePostsRequest
		st := &requestState{
			campaignID: "c1", campaign: postTypeCampaign(), maxGeneratePosts: 10,
			generatePosts: func(_ context.Context, req content_plan.GeneratePostsRequest, _ content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error) {
				got = req
				return &content_plan.ContentPlanResponse{Language: "de"}, nil
			},
		}
		out, err := toolGeneratePosts(withRequestState(t.Context(), st), GeneratePostsInput{Platforms: []string{"LinkedIn"}, PostType: "article", Language: in})
		if err != nil || out.Status != assistantkit.StatusOK {
			t.Fatalf("%q: out = %+v, err = %v", in, out, err)
		}
		if got.LanguageOverride != want {
			t.Errorf("%q: engine got override %q, want %q", in, got.LanguageOverride, want)
		}
		if st.generatedPostsResult == nil || st.generatedPostsResult.Language != "de" {
			t.Errorf("%q: result = %+v, want the engine's language", in, st.generatedPostsResult)
		}
	}
}

func TestRunContentPlan_PassesTheLanguageOverride(t *testing.T) {
	var got content_plan.ContentPlanRequest
	st := &requestState{
		campaignID: "c1", campaign: postTypeCampaign(),
		contentPlan: func(_ context.Context, req content_plan.ContentPlanRequest, _ content_plan.OnEventFunc) (*content_plan.ContentPlanResponse, error) {
			got = req
			return &content_plan.ContentPlanResponse{Language: "fr"}, nil
		},
	}
	if _, err := toolRunContentPlan(withRequestState(t.Context(), st), RunContentPlanInput{Exploratory: true, Language: "fr"}); err != nil {
		t.Fatal(err)
	}
	if got.LanguageOverride != "fr" {
		t.Errorf("engine got override %q, want fr", got.LanguageOverride)
	}
	if st.contentPlanResult == nil || st.contentPlanResult.Language != "fr" {
		t.Errorf("result = %+v, want language fr", st.contentPlanResult)
	}
}
