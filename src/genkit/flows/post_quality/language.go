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

// countMismatch counts one fresh assessment of a post that isn't in its
// campaign's language and wasn't kept that way.
func countMismatch(lang *models.EvaluationLanguage) {
	if lang != nil && lang.Mismatch {
		languageMismatches.Add(1)
	}
}

// recordPostLanguage stores the detected language on the post. The
// assessment scores the latest saved version, so the language is written only
// while the live body is still that version: newer editor text keeps the
// post's language until it is assessed itself. A reused assessment calls it
// again, so a write skipped then lands once the live body is back on the
// scored version. Best-effort: a failed write leaves the previous language and
// is logged, never failing the assessment.
func recordPostLanguage(ctx context.Context, repos PostQualityRepos, post *models.Post, lang *models.EvaluationLanguage) {
	if lang == nil || repos.PostLanguage == nil || lang.Detected == post.Language {
		return
	}
	live, err := repos.Posts.GetByID(ctx, post.ID)
	if err != nil {
		slog.WarnContext(ctx, "record post language: reload", logging.AttrComponent, "genkit.post_quality", "post_id", post.ID, logging.AttrError, err)
		return
	}
	if live.AppendLink(live.Content) != post.Content {
		return
	}
	wrote, err := repos.PostLanguage.SetLanguage(ctx, post.ID, lang.Detected, live.Content)
	if err != nil {
		slog.WarnContext(ctx, "record post language", logging.AttrComponent, "genkit.post_quality", "post_id", post.ID, logging.AttrError, err)
		return
	}
	if wrote {
		post.Language = lang.Detected
	}
}

// scoredThisBody reports whether a reused assessment scored the body being
// assessed now. Publication (and a row from before content hashes) reuses an
// assessment of an older body too, whose language is only that body's.
func scoredThisBody(cached *models.PostEvaluation, in *inputs) bool {
	return cached.ContentHash != "" && cached.ContentHash == in.contentHash
}

// currentLanguage re-reads a stored assessment's language block against the
// campaign's language and the language the owner kept, as they are now. The
// detected code is a fact about the body; whether it is a mismatch is not, so
// keeping a language or switching the campaign changes the flag without a new
// model call.
func currentLanguage(eval *models.PostEvaluation, kept, campaign string) {
	if eval == nil || eval.Result.Language == nil {
		return
	}
	eval.Result.Language = models.NewEvaluationLanguage(eval.Result.Language.Detected, campaign, kept)
}
