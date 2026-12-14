package repository

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// LanguageChangeCounts is what a campaign holds that a language change either
// redoes or leaves as it is.
type LanguageChangeCounts struct {
	// AssetsToReread are the campaign's asset lenses; each is re-run.
	AssetsToReread int
	// IdeasToReplace are lens ideas nobody decided on, merged or asked for
	// with "more ideas": a re-run deletes them and writes new ones.
	IdeasToReplace int
	// IdeasKept are the campaign's ideas marked yes or later.
	IdeasKept int
	// Drafts are posts not yet scheduled: planned, draft or ready.
	Drafts int
	// ScheduledOrPublished are posts already handed to a publisher.
	ScheduledOrPublished int
}

// LanguageChangeRepository counts what a campaign language change touches.
type LanguageChangeRepository interface {
	Counts(ctx context.Context, campaignID string) (LanguageChangeCounts, error)
}

type languageChangeRepository struct {
	db *bun.DB
}

func NewLanguageChangeRepository(db *bun.DB) LanguageChangeRepository {
	return &languageChangeRepository{db: db}
}

func (r *languageChangeRepository) Counts(ctx context.Context, campaignID string) (LanguageChangeCounts, error) {
	var out LanguageChangeCounts
	counts := []struct {
		dst *int
		q   *bun.SelectQuery
	}{
		{&out.AssetsToReread, r.db.NewSelect().Model((*models.AssetAnalysis)(nil)).
			Where("aa.campaign_id = ?", campaignID)},
		{&out.IdeasToReplace, r.db.NewSelect().Model((*models.Idea)(nil)).
			Join("JOIN asset_analyses AS aa ON aa.id = i.asset_analysis_id").
			Where("aa.campaign_id = ?", campaignID).
			Where("i.verdict IS NULL").
			Where("i.merged_at IS NULL").
			Where("i.distill_run_id IS NULL")},
		{&out.IdeasKept, r.db.NewSelect().Model((*models.Idea)(nil)).
			Where("i.campaign_id = ?", campaignID).
			Where("i.verdict IN (?)", bun.List([]models.IdeaVerdict{models.IdeaVerdictYes, models.IdeaVerdictLater})).
			Where("i.merged_at IS NULL")},
		{&out.Drafts, r.db.NewSelect().Model((*models.Post)(nil)).
			Where("po.campaign_id = ?", campaignID).
			Where("po.status IN (?)", bun.List([]models.PostStatus{
				models.PostStatusPlanned, models.PostStatusDraft, models.PostStatusReadyForPublish,
			}))},
		{&out.ScheduledOrPublished, r.db.NewSelect().Model((*models.Post)(nil)).
			Where("po.campaign_id = ?", campaignID).
			Where("po.status IN (?)", bun.List([]models.PostStatus{
				models.PostStatusScheduled, models.PostStatusScheduledForManualPublish, models.PostStatusPublished,
			}))},
	}
	for _, c := range counts {
		n, err := CountRows(ctx, c.q)
		if err != nil {
			return LanguageChangeCounts{}, err
		}
		*c.dst = n
	}
	return out, nil
}
