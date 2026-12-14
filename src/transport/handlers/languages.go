package handlers

import (
	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/language"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// LanguagesHandler serves the languages a campaign can be written in.
type LanguagesHandler struct {
	campaigns repository.CampaignRepository
	auth      fiber.Handler
}

func NewLanguagesHandler(campaigns repository.CampaignRepository, auth fiber.Handler) *LanguagesHandler {
	return &LanguagesHandler{campaigns: campaigns, auth: auth}
}

func (h *LanguagesHandler) Register(app *fiber.App) {
	app.Get("/api/languages", h.auth, h.List)
}

// languagesResponse is the catalog plus the workspace's own languages.
type languagesResponse struct {
	Languages []language.Language `json:"languages"`
	// UsedInWorkspace lists the languages of the workspace's live campaigns,
	// the most used first; its first entry is a new campaign's default.
	UsedInWorkspace []string `json:"used_in_workspace"`
}

// List godoc
// @Summary      List campaign languages
// @Description  The languages Ogen writes campaign content in, ordered by English
// @Description  name, and the ones the workspace's live campaigns use, most used first.
// @Tags         campaigns
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  languagesResponse
// @Failure      401  {object}  map[string]string
// @Router       /api/languages [get]
func (h *LanguagesHandler) List(c *fiber.Ctx) error {
	used, err := h.campaigns.LanguagesInUse(reqCtx(c))
	if err != nil {
		return err
	}
	c.Set(fiber.HeaderCacheControl, "private, max-age=60")
	return c.JSON(languagesResponse{Languages: language.All(), UsedInWorkspace: used})
}
