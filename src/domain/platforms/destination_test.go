package platforms

import (
	"slices"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func pinPlatform() *models.Platform {
	return &models.Platform{
		ID: "pin", Name: "Pinterest", ZernioID: "pinterest",
		PostTypes: models.PostTypeMap{"image-post": "Image Pin", "video": "Video Pin"},
		TextConstraints: models.TextConstraints{
			MaxContentChars: 800, MaxTitleChars: 100, RequiresTitle: true, DestinationLink: true,
		},
	}
}

func rulesOf(errs []ValidationError) []string {
	var out []string
	for _, e := range errs {
		out = append(out, e.Rule)
	}
	return out
}

func TestPinPublishRules(t *testing.T) {
	cases := []struct {
		name, title, link string
		want              string // the rule expected, "" for none of the pin rules
	}{
		{"title and full https link", "Lemon pasta", "https://ogen.app/recipes/lemon-pasta", ""},
		{"no link is fine", "Lemon pasta", "", ""},
		{"no title", "  ", "https://ogen.app/", RuleRequiresTitle},
		{"http link", "Lemon pasta", "http://ogen.app/recipes", RuleLinkNotHTTPS},
		{"short link", "Lemon pasta", "https://bit.ly/3xLemon", RuleLinkShortened},
		{"short link with www", "Lemon pasta", "https://www.tinyurl.com/abc", RuleLinkShortened},
		{"not a URL", "Lemon pasta", "ogen app", RuleInvalidLink},
	}
	pinRules := []string{RuleRequiresTitle, RuleLinkNotHTTPS, RuleLinkShortened, RuleInvalidLink}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			post := &models.Post{PlatformPostType: "image-post", Title: tc.title, Content: "Creamy pasta", CTAUrl: tc.link}
			got := slices.DeleteFunc(rulesOf(ValidatePostType(post, pinPlatform(), nil)), func(r string) bool {
				return !slices.Contains(pinRules, r)
			})
			switch {
			case tc.want == "" && len(got) > 0:
				t.Errorf("unexpected rules %v", got)
			case tc.want != "" && !slices.Equal(got, []string{tc.want}):
				t.Errorf("rules %v, want [%s]", got, tc.want)
			}
		})
	}
}

func TestPinRulesStayOffElsewhere(t *testing.T) {
	li := &models.Platform{ID: "li", Name: "LinkedIn", PostTypes: models.PostTypeMap{"text-post": "Post"}}
	post := &models.Post{PlatformPostType: "text-post", Content: "hi", CTAUrl: "http://bit.ly/x"}
	if got := rulesOf(ValidatePostType(post, li, nil)); len(got) != 0 {
		t.Errorf("LinkedIn post got pin rules: %v", got)
	}
}

func TestPinAdvice(t *testing.T) {
	post := &models.Post{CTAUrl: ""}
	atts := []models.PostAttachment{
		{ID: "a1", MimeType: "image/jpeg", Width: 1080, Height: 1080},
		{ID: "a2", MimeType: "image/png", Width: 1000, Height: 1500, AltText: "A bowl of pasta"},
		{ID: "v1", MimeType: "video/mp4", Width: 1080, Height: 1920},
	}
	got := PinAdvice(post, atts, 2)
	want := []Advice{
		{Code: AdviceImageNot2x3, AttachmentID: "a1"},
		{Code: AdviceAltTextMissing, AttachmentID: "a1"},
		{Code: AdviceLinkMissing},
		{Code: AdviceLinkRepeated, Count: 2},
	}
	if len(got) != len(want) {
		t.Fatalf("advice %+v", got)
	}
	for i := range want {
		if got[i].Code != want[i].Code || got[i].AttachmentID != want[i].AttachmentID || got[i].Count != want[i].Count || got[i].Message == "" {
			t.Errorf("advice[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestNormalizeLink(t *testing.T) {
	a := NormalizeLink("https://WWW.Ogen.app/recipes/lemon-pasta/?utm_source=pinterest&id=7#top")
	b := NormalizeLink("https://ogen.app/recipes/lemon-pasta?id=7")
	if a != b {
		t.Errorf("%q != %q", a, b)
	}
	if NormalizeLink("https://ogen.app/a") == NormalizeLink("https://ogen.app/b") {
		t.Error("different pages compared equal")
	}
}
