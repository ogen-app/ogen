package handlers

import (
	"expvar"
	"log/slog"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/language"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// analysesPerMonth is the entitlement each asset re-read counts against.
const analysesPerMonth = "asset_analyses_per_month"

var campaignLanguageChanges = expvar.NewInt("ogen_campaign_language_changes_total")

// normalizeCampaignLanguage maps a language present in the request to a
// catalog code in place. It reports false, having written the 422, when the
// value isn't one Ogen writes in. An empty or null value means "not picked".
func normalizeCampaignLanguage(c *fiber.Ctx, req *campaignRequest) (bool, error) {
	if !req.Language.Present {
		return true, nil
	}
	code, ok := language.Normalize(req.Language.orZero())
	if !ok {
		return false, rejectUnsupportedLanguage(c)
	}
	req.Language.Value = &code
	return true, nil
}

func rejectUnsupportedLanguage(c *fiber.Ctx) error {
	return rejectCode(c, fiber.StatusUnprocessableEntity, "unsupported_language",
		"language is not one Ogen writes in; see GET /api/languages")
}

// languageChanged records a campaign's switch to another language and re-runs
// its asset lenses at once, so the summaries and ideas follow the new language
// without the brief-edit debounce.
func (h *CampaignsHandler) languageChanged(c *fiber.Ctx, campaign *models.Campaign, from string) {
	campaignLanguageChanges.Add(1)
	h.recordActivity(c, activity.CategoryCampaign, "campaign_language_changed",
		activity.WithEntity("campaign", campaign.ID),
		activity.WithPayload(map[string]any{"from": from, "to": campaign.Language}),
	)
	if h.analysis == nil {
		return
	}
	tenantID, ok := tenantctx.From(reqCtx(c))
	if !ok {
		return
	}
	if err := h.analysis.Rebrief(reqCtx(c), tenantID, campaign.ID); err != nil {
		slog.WarnContext(reqCtx(c), "re-running asset analyses after a language change failed",
			logging.AttrError, err, "campaign_id", campaign.ID)
	}
}

// languageChangePreview is what switching a campaign to another language
// would redo and what it leaves as it is.
type languageChangePreview struct {
	Language             string `json:"language"`
	AssetsToReread       int    `json:"assets_to_reread"`
	IdeasToReplace       int    `json:"ideas_to_replace"`
	IdeasKept            int    `json:"ideas_kept"`
	Drafts               int    `json:"drafts"`
	ScheduledOrPublished int    `json:"scheduled_or_published"`
	// AnalysesLeftThisMonth is null when the plan sets no monthly cap.
	AnalysesLeftThisMonth *int64 `json:"analyses_left_this_month" extensions:"x-nullable"`
}

// LanguageChangePreview godoc
// @Summary      Preview a campaign language change
// @Description  Counts what switching the campaign to another language would redo
// @Description  (asset summaries re-read, undecided lens ideas replaced) and what it
// @Description  leaves (kept ideas, drafts, scheduled and published posts), with the
// @Description  asset analyses left this month. The current language counts nothing.
// @Tags         campaigns
// @Produce      json
// @Security     CookieAuth
// @Param        id        path      string  true  "Campaign Sqid"
// @Param        language  query     string  true  "ISO 639-1 code from GET /api/languages"
// @Success      200  {object}  languageChangePreview
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Failure      422  {object}  map[string]string  "unsupported_language"
// @Router       /api/campaigns/{id}/language-change [get]
func (h *CampaignsHandler) LanguageChangePreview(c *fiber.Ctx) error {
	code, ok := language.Normalize(c.Query("language"))
	if !ok || code == "" {
		return rejectUnsupportedLanguage(c)
	}
	campaign, err := h.repo.GetByID(reqCtx(c), c.Params("id"))
	if err != nil {
		return notFound(err, "campaign not found")
	}
	out := languageChangePreview{Language: code}
	if code == campaign.Language || h.languageChange == nil {
		return c.JSON(out)
	}
	counts, err := h.languageChange.Counts(reqCtx(c), campaign.ID)
	if err != nil {
		return err
	}
	out.AssetsToReread = counts.AssetsToReread
	out.IdeasToReplace = counts.IdeasToReplace
	out.IdeasKept = counts.IdeasKept
	out.Drafts = counts.Drafts
	out.ScheduledOrPublished = counts.ScheduledOrPublished
	if tenantID, ok := tenantctx.From(reqCtx(c)); ok {
		out.AnalysesLeftThisMonth = h.analysesLeft(c, tenantID)
	}
	return c.JSON(out)
}

// analysesLeft is the tenant's remaining monthly asset analyses, or nil when
// uncapped. It only reads the limiter, so a preview never counts as a run.
func (h *CampaignsHandler) analysesLeft(c *fiber.Ctx, tenantID string) *int64 {
	limit := h.limiter.NumericLimit(reqCtx(c), tenantID, analysesPerMonth)
	if limit == nil {
		return nil
	}
	used, _ := h.limiter.CurrentUsage(reqCtx(c), tenantID, analysesPerMonth)
	return new(max(*limit-used, 0))
}
