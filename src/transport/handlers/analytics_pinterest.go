package handlers

import (
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/usecase/analytics"
)

// PinterestInsights godoc
// @Summary      Pinterest account insights
// @Description  Account totals for a connected Pinterest account: impressions,
// @Description  engagements, saves, pin clicks, outbound clicks and followers.
// @Description  Live read-through to Zernio, cached. Pinterest keeps 89 days, so
// @Description  an older from is moved up, and leaves out the last 1–2 days
// @Description  while it counts them. Returns {available:false,
// @Description  reason:"addon_required"} without the Analytics add-on.
// @Tags         analytics
// @Produce      json
// @Security     CookieAuth
// @Param        account_id  query  string   true   "Pinterest social account id"
// @Param        from        query  string   false  "Start date YYYY-MM-DD (default 30 days before to)"
// @Param        to          query  string   false  "End date YYYY-MM-DD (default today)"
// @Param        series      query  boolean  false  "Include daily values"
// @Success      200  {object}  handlers.insightEnvelope
// @Failure      400  {object}  map[string]string  "range_too_old: the range ends more than 89 days ago"
// @Failure      404  {object}  map[string]string
// @Failure      502  {object}  map[string]string
// @Router       /api/analytics/pinterest/account-insights [get]
func (h *AnalyticsHandler) PinterestInsights(c *fiber.Ctx) error {
	accountID := c.Query("account_id")
	if accountID == "" {
		return fiber.NewError(fiber.StatusBadRequest, "account_id is required")
	}
	var from, to time.Time
	for name, dst := range map[string]*time.Time{"from": &from, "to": &to} {
		if v := c.Query(name); v != "" {
			t, err := time.Parse(time.DateOnly, v)
			if err != nil {
				return fiber.NewError(fiber.StatusBadRequest, name+" must be YYYY-MM-DD")
			}
			*dst = t
		}
	}
	if h.accounts != nil {
		accounts, err := h.accounts.ListByIDs(reqCtx(c), []string{accountID})
		if err != nil {
			return err
		}
		if len(accounts) == 0 {
			return fiber.NewError(fiber.StatusNotFound, "account_not_found")
		}
		if accounts[0].Platform != "pinterest" {
			return fiber.NewError(fiber.StatusBadRequest, "not_pinterest")
		}
	}
	data, reason, err := h.Service().PinterestInsights(reqCtx(c), accountID, from, to, c.QueryBool("series", false))
	if errors.Is(err, analytics.ErrRangeTooOld) {
		return fiber.NewError(fiber.StatusBadRequest, "range_too_old")
	}
	if errors.Is(err, analytics.ErrUpstream) {
		return fiber.NewError(fiber.StatusBadGateway, "analytics upstream unavailable")
	}
	if err != nil {
		return err
	}
	if reason != "" {
		return c.JSON(insightEnvelope{Available: false, Reason: reason})
	}
	return c.JSON(insightEnvelope{Available: true, Data: data})
}
