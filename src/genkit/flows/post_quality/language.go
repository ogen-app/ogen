package post_quality

import (
	"context"
	"expvar"
	"log/slog"

	"github.com/ogen-app/ogen/src/domain/language"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// languageMismatches counts assessments whose post isn't in its campaign's
// language and wasn't kept that way on purpose.
var languageMismatches = expvar.NewInt("ogen_post_language_mismatch_total")

// detectedLanguage turns the code the Correctness call reported into the
// result's language block. A code outside the catalog is unknown: the block
// is nil and the post keeps its stored language.
func detectedLanguage(reported, campaign, kept string) *models.EvaluationLanguage {
	code, ok := language.Normalize(reported)
	if !ok || code == "" {
		return nil
	}
	return models.NewEvaluationLanguage(code, campaign, kept)
}

// recordPostLanguage stores the detected language on the post and counts a
// mismatch. Best-effort: a failed write leaves the previous language and is
// logged, never failing the assessment.
func recordPostLanguage(ctx context.Context, repos PostQualityRepos, post *models.Post, lang *models.EvaluationLanguage) {
	if lang == nil {
		return
	}
	if lang.Mismatch {
		languageMismatches.Add(1)
	}
	if repos.PostLanguage == nil || lang.Detected == post.Language {
		return
	}
	if err := repos.PostLanguage.SetLanguage(ctx, post.ID, lang.Detected); err != nil {
		slog.WarnContext(ctx, "record post language", logging.AttrComponent, "genkit.post_quality", "post_id", post.ID, logging.AttrError, err)
		return
	}
	post.Language = lang.Detected
}
