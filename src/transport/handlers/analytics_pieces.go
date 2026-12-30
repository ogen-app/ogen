package handlers

import (
	"errors"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/analytics/timeframe"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/analytics"
)

// WithPieces enables the reads that measure a message across platforms: a
// set's totals and comparison, performers by message, and the campaign grid.
func (h *AnalyticsHandler) WithPieces(pieces repository.PieceRepository) *AnalyticsHandler {
	h.pieces = pieces
	return h
}

// PieceStats godoc
// @Summary      A message across platforms
// @Description  Each published post of a set side by side: its platform's own audience figure
// @Description  (seen_by, never summed), its counts, engagement rate and how it did against
// @Description  its platform's usual (engagement-rate basis), with the counts summed over the
// @Description  set and the post that did best. interactions = reactions + comments + shares +
// @Description  link clicks; engagements = reactions + comments + shares.
// @Tags         analytics
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Set id"
// @Success      200  {object}  map[string]interface{}  "{available, reason, data: PieceStatsResult}"
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "piece_not_found"
// @Router       /api/analytics/pieces/{id} [get]
func (h *AnalyticsHandler) PieceStats(c *fiber.Ctx) error {
	res, reason, err := h.Service().PieceStats(reqCtx(c), c.Params("id"))
	if errors.Is(err, analytics.ErrPieceNotFound) {
		return fiber.NewError(fiber.StatusNotFound, "piece_not_found")
	}
	if err != nil {
		return err
	}
	if res == nil {
		return c.JSON(insightEnvelope{Available: false, Reason: reason})
	}
	return c.JSON(insightEnvelope{Available: true, Data: res})
}

// resolveWindow reads the window|from|to params, as the boards do.
func resolveWindow(c *fiber.Ctx) (timeframe.Range, error) {
	rng, err := timeframe.Resolve(c.Query("from"), c.Query("to"), c.Query("window"), "", time.Now().UTC())
	if err == nil {
		return rng, nil
	}
	if errors.Is(err, timeframe.ErrWindowTooLarge) {
		return rng, fiber.NewError(fiber.StatusBadRequest, "window_too_large")
	}
	return rng, fiber.NewError(fiber.StatusBadRequest, "invalid_range")
}

// Messages godoc
// @Summary      Where each message worked
// @Description  A campaign's messages dated in the window against every platform one of them
// @Description  went out on: each cell the member there, its engagement rate against its
// @Description  platform's usual; null where the message wasn't adapted to the platform.
// @Tags         analytics
// @Produce      json
// @Security     CookieAuth
// @Param        campaign_id  query string true  "The campaign"
// @Param        window       query string false "Relative window shorthand, e.g. 28d (default 28d)"
// @Param        from         query string false "Inclusive start date YYYY-MM-DD (with to, overrides window)"
// @Param        to           query string false "Inclusive end date YYYY-MM-DD"
// @Success      200 {object} map[string]interface{}  "{available, reason, data: MessagesResult}"
// @Failure      400 {object} map[string]string  "campaign_required, invalid_range or window_too_large"
// @Failure      401 {object} map[string]string
// @Failure      404 {object} map[string]string  "campaign not found"
// @Router       /api/analytics/messages [get]
func (h *AnalyticsHandler) Messages(c *fiber.Ctx) error {
	campaignID := strings.TrimSpace(c.Query("campaign_id"))
	if campaignID == "" {
		return fiber.NewError(fiber.StatusBadRequest, "campaign_required")
	}
	rng, err := resolveWindow(c)
	if err != nil {
		return err
	}
	res, reason, err := h.Service().Messages(reqCtx(c), rng, campaignID)
	if errors.Is(err, analytics.ErrCampaignNotFound) {
		return fiber.NewError(fiber.StatusNotFound, "campaign not found")
	}
	if err != nil {
		return err
	}
	if res == nil {
		return c.JSON(insightEnvelope{Available: false, Reason: reason})
	}
	return c.JSON(insightEnvelope{Available: true, Data: res})
}
