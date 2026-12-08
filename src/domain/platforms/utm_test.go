package platforms

import "testing"

func TestTagLink(t *testing.T) {
	cases := []struct {
		name, link, campaign, want string
	}{
		{"plain link", "https://ogen.app/recipes/lemon-pasta", "Spring Recipes",
			"https://ogen.app/recipes/lemon-pasta?utm_campaign=spring-recipes&utm_medium=social&utm_source=pinterest"},
		{"keeps the link's own parameters", "https://ogen.app/p?id=7&utm_source=newsletter#top", "Spring",
			"https://ogen.app/p?id=7&utm_campaign=spring&utm_medium=social&utm_source=newsletter#top"},
		{"no campaign name", "https://ogen.app/", "",
			"https://ogen.app/?utm_medium=social&utm_source=pinterest"},
		{"not a URL", "ogen app", "Spring", "ogen app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TagLink(tc.link, "pinterest", tc.campaign); got != tc.want {
				t.Errorf("TagLink = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCampaignSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Spring Recipes 2027!": "spring-recipes-2027",
		"  Été — Rentrée ":     "été-rentrée",
		"!!!":                  "",
	} {
		if got := CampaignSlug(in); got != want {
			t.Errorf("CampaignSlug(%q) = %q, want %q", in, got, want)
		}
	}
}
