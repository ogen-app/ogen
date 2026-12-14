package post_quality

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestDetectedLanguage(t *testing.T) {
	tests := []struct {
		name                     string
		reported, campaign, kept string
		want                     *models.EvaluationLanguage
	}{
		{"same as campaign", "de", "de", "", &models.EvaluationLanguage{Detected: "de", Campaign: "de"}},
		{"differs", "en", "de", "", &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true}},
		{"kept on purpose", "en", "de", "en", &models.EvaluationLanguage{Detected: "en", Campaign: "de"}},
		{"kept another language", "fr", "de", "en", &models.EvaluationLanguage{Detected: "fr", Campaign: "de", Mismatch: true}},
		{"campaign has none", "en", "", "", &models.EvaluationLanguage{Detected: "en"}},
		{"region and case", "EN-gb", "de", "", &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true}},
		{"unknown code", "xx", "de", "", nil},
		{"not reported", "", "de", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detectedLanguage(tt.reported, tt.campaign, tt.kept)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("detectedLanguage(%q, %q, %q) = %+v, want %+v", tt.reported, tt.campaign, tt.kept, got, tt.want)
			}
		})
	}
}

type fakeLanguageRepo struct {
	set []string
	err error
}

func (f *fakeLanguageRepo) SetLanguage(_ context.Context, postID, code, content string) (bool, error) {
	f.set = append(f.set, postID+"="+code+"@"+content)
	return f.err == nil, f.err
}

func (f *fakeLanguageRepo) SetLanguageKept(context.Context, string, string) (bool, error) {
	return true, nil
}

// livePosts answers GetByID with the post's live body.
type livePosts struct {
	repository.PostRepository
	content string
}

func (l livePosts) GetByID(_ context.Context, id string) (*models.Post, error) {
	return &models.Post{ID: id, Content: l.content}, nil
}

func TestRecordPostLanguage(t *testing.T) {
	repos := func(repo *fakeLanguageRepo, live string) PostQualityRepos {
		return PostQualityRepos{PostLanguage: repo, Posts: livePosts{content: live}}
	}
	t.Run("writes a changed language keyed on the live body", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		post := &models.Post{ID: "p1", Language: "de", Content: "Hello"}
		recordPostLanguage(t.Context(), repos(repo, "Hello"), post, &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true})
		if len(repo.set) != 1 || repo.set[0] != "p1=en@Hello" || post.Language != "en" {
			t.Fatalf("set = %v, post.Language = %q", repo.set, post.Language)
		}
	})
	t.Run("skips when the scored version is older than the live body", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		post := &models.Post{ID: "p1", Language: "de", Content: "Hello"}
		recordPostLanguage(t.Context(), repos(repo, "Hallo, neu geschrieben"), post, &models.EvaluationLanguage{Detected: "en", Campaign: "de"})
		if len(repo.set) != 0 || post.Language != "de" {
			t.Fatalf("set = %v, post.Language = %q; an older version must not relabel the live body", repo.set, post.Language)
		}
	})
	t.Run("a skipped write lands once the live body is back on the scored version", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		lang := &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true}
		post := &models.Post{ID: "p1", Language: "de", Content: "Hello"}
		recordPostLanguage(t.Context(), repos(repo, "Hallo, neu"), post, lang)
		recordPostLanguage(t.Context(), repos(repo, "Hello"), post, lang)
		if len(repo.set) != 1 || post.Language != "en" {
			t.Fatalf("set = %v, post.Language = %q; the reused assessment must retry the write", repo.set, post.Language)
		}
	})
	t.Run("skips an unchanged language", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		recordPostLanguage(t.Context(), repos(repo, "Hallo"), &models.Post{ID: "p1", Language: "de", Content: "Hallo"}, &models.EvaluationLanguage{Detected: "de", Campaign: "de"})
		if len(repo.set) != 0 {
			t.Fatalf("set = %v, want none", repo.set)
		}
	})
	t.Run("a failed write keeps the old language", func(t *testing.T) {
		repo := &fakeLanguageRepo{err: errors.New("boom")}
		post := &models.Post{ID: "p1", Language: "de", Content: "Hello"}
		recordPostLanguage(t.Context(), repos(repo, "Hello"), post, &models.EvaluationLanguage{Detected: "en"})
		if post.Language != "de" {
			t.Fatalf("post.Language = %q, want de", post.Language)
		}
	})
	t.Run("nil block and nil repo are no-ops", func(t *testing.T) {
		recordPostLanguage(t.Context(), PostQualityRepos{}, &models.Post{ID: "p1"}, nil)
		recordPostLanguage(t.Context(), PostQualityRepos{}, &models.Post{ID: "p1"}, &models.EvaluationLanguage{Detected: "en"})
	})
}

func TestScoredThisBody(t *testing.T) {
	in := &inputs{contentHash: "h-german"}
	for name, c := range map[string]struct {
		cached string
		want   bool
	}{
		"the same body":                        {"h-german", true},
		"an older body, reused on publication": {"h-english", false},
		"a row from before content hashes":     {"", false},
	} {
		if got := scoredThisBody(&models.PostEvaluation{ContentHash: c.cached}, in); got != c.want {
			t.Errorf("%s: scoredThisBody = %v, want %v", name, got, c.want)
		}
	}
}

func TestCurrentLanguage(t *testing.T) {
	stored := func() *models.PostEvaluation {
		return &models.PostEvaluation{Result: models.EvaluationResult{
			Language: &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true},
		}}
	}
	eval := stored()
	currentLanguage(eval, "en", "de")
	if eval.Result.Language.Mismatch {
		t.Fatal("keeping the detected language must clear the stored mismatch")
	}
	eval = stored()
	currentLanguage(eval, "", "en")
	if eval.Result.Language.Mismatch || eval.Result.Language.Campaign != "en" {
		t.Fatalf("a campaign switched to the detected language = %+v, want no mismatch", eval.Result.Language)
	}
	eval = &models.PostEvaluation{}
	currentLanguage(eval, "en", "de")
	if eval.Result.Language != nil {
		t.Fatal("an assessment without a detected language stays without one")
	}
	currentLanguage(nil, "en", "de")
}

func TestOnlyCorrectnessAsksForLanguage(t *testing.T) {
	if instr := dimensionInstruction("Correctness"); !strings.Contains(instr, "ISO 639-1") {
		t.Fatalf("Correctness instruction does not ask for the language: %q", instr)
	}
	if instr := dimensionInstruction("Clarity"); strings.Contains(instr, "ISO 639-1") {
		t.Fatalf("Clarity instruction asks for the language: %q", instr)
	}
}
