package post_quality

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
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

func (f *fakeLanguageRepo) SetLanguage(_ context.Context, postID, code string) error {
	f.set = append(f.set, postID+"="+code)
	return f.err
}

func (f *fakeLanguageRepo) SetLanguageKept(context.Context, string, string) (bool, error) {
	return true, nil
}

func TestRecordPostLanguage(t *testing.T) {
	t.Run("writes a changed language", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		post := &models.Post{ID: "p1", Language: "de"}
		recordPostLanguage(t.Context(), PostQualityRepos{PostLanguage: repo}, post, &models.EvaluationLanguage{Detected: "en", Campaign: "de", Mismatch: true})
		if len(repo.set) != 1 || repo.set[0] != "p1=en" || post.Language != "en" {
			t.Fatalf("set = %v, post.Language = %q", repo.set, post.Language)
		}
	})
	t.Run("skips an unchanged language", func(t *testing.T) {
		repo := &fakeLanguageRepo{}
		recordPostLanguage(t.Context(), PostQualityRepos{PostLanguage: repo}, &models.Post{ID: "p1", Language: "de"}, &models.EvaluationLanguage{Detected: "de", Campaign: "de"})
		if len(repo.set) != 0 {
			t.Fatalf("set = %v, want none", repo.set)
		}
	})
	t.Run("a failed write keeps the old language", func(t *testing.T) {
		repo := &fakeLanguageRepo{err: errors.New("boom")}
		post := &models.Post{ID: "p1", Language: "de"}
		recordPostLanguage(t.Context(), PostQualityRepos{PostLanguage: repo}, post, &models.EvaluationLanguage{Detected: "en"})
		if post.Language != "de" {
			t.Fatalf("post.Language = %q, want de", post.Language)
		}
	})
	t.Run("nil block and nil repo are no-ops", func(t *testing.T) {
		recordPostLanguage(t.Context(), PostQualityRepos{}, &models.Post{ID: "p1"}, nil)
		recordPostLanguage(t.Context(), PostQualityRepos{}, &models.Post{ID: "p1"}, &models.EvaluationLanguage{Detected: "en"})
	})
}

func TestOnlyCorrectnessAsksForLanguage(t *testing.T) {
	if instr := dimensionInstruction("Correctness"); !strings.Contains(instr, "ISO 639-1") {
		t.Fatalf("Correctness instruction does not ask for the language: %q", instr)
	}
	if instr := dimensionInstruction("Clarity"); strings.Contains(instr, "ISO 639-1") {
		t.Fatalf("Clarity instruction asks for the language: %q", instr)
	}
}
