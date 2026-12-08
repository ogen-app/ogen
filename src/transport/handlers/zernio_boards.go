package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
)

// WithBoards serves the Pinterest board endpoints and records the board picked
// at connect as the account's default; without it the board endpoints answer
// 404 and connect records nothing.
func (h *ZernioHandler) WithBoards(s *pinterestboards.Service) *ZernioHandler {
	h.boards = s
	return h
}

func (h *ZernioHandler) registerBoards(g fiber.Router) {
	g.Get("/accounts/:id/boards", h.ListBoards)
	g.Post("/accounts/:id/boards", h.CreateBoard)
	g.Put("/accounts/:id/boards/default", h.SetDefaultBoard)
	g.Put("/accounts/:id/settings", h.UpdateAccountSettings)
}

type boardsResponse struct {
	AccountID      string                      `json:"accountId"`
	DefaultBoardID string                      `json:"defaultBoardId,omitempty"`
	Boards         []models.SocialAccountBoard `json:"boards"`
}

// activeAccount loads the caller tenant's active account named by :id.
func (h *ZernioHandler) activeAccount(c *fiber.Ctx) (*models.SocialAccount, error) {
	if !h.integ.Enabled() {
		return nil, fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	profileID, _, err := h.settings.Get(reqCtx(c), zernio.SettingProfileID)
	if err != nil {
		return nil, err
	}
	if profileID == "" {
		return nil, fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}
	account, err := h.accounts.GetActive(reqCtx(c), profileID, c.Params("id"))
	if err != nil {
		return nil, notFound(err, "account_not_found")
	}
	return account, nil
}

// boardError maps a board service error to an HTTP answer.
func boardError(c *fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, pinterestboards.ErrNotPinterest):
		return fiber.NewError(fiber.StatusBadRequest, "not_pinterest")
	case errors.Is(err, pinterestboards.ErrReconnect):
		return fiber.NewError(fiber.StatusConflict, "reconnect_required")
	case errors.Is(err, pinterestboards.ErrBoardNotFound):
		return fiber.NewError(fiber.StatusNotFound, "board_not_found")
	case errors.Is(err, pinterestboards.ErrBoardNameTaken):
		return fiber.NewError(fiber.StatusConflict, "board_name_taken")
	}
	if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
		slog.WarnContext(reqCtx(c), "pinterest boards call failed",
			logging.AttrComponent, "zernio", "status", apiErr.Status, "reason", apiErr.Message)
		return fiber.NewError(http.StatusBadGateway, "integration_degraded")
	}
	return err
}

func (h *ZernioHandler) boardsEnabled() error {
	if h.boards == nil {
		return fiber.NewError(fiber.StatusNotFound, "not_found")
	}
	return nil
}

// ListBoards godoc
// @Summary      List a Pinterest account's boards
// @Description  Returns the boards of a connected Pinterest account, most
// @Description  recently used first. The stored list is refreshed from Zernio
// @Description  when it is older than 15 minutes, or when refresh=true.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id       path   string   true   "Social account id"
// @Param        refresh  query  boolean  false  "Refresh from Zernio first"
// @Success      200  {object}  boardsResponse
// @Failure      400  {object}  map[string]string  "not_pinterest"
// @Failure      404  {object}  map[string]string  "account_not_found"
// @Failure      409  {object}  map[string]string  "integration_disabled | reconnect_required"
// @Failure      502  {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/accounts/{id}/boards [get]
func (h *ZernioHandler) ListBoards(c *fiber.Ctx) error {
	if err := h.boardsEnabled(); err != nil {
		return err
	}
	account, err := h.activeAccount(c)
	if err != nil {
		return err
	}
	boards, err := h.boards.List(reqCtx(c), account, c.QueryBool("refresh", false))
	if err != nil {
		return boardError(c, err)
	}
	resp := boardsResponse{AccountID: account.ID, Boards: boards}
	if resp.Boards == nil {
		resp.Boards = []models.SocialAccountBoard{}
	}
	for _, b := range boards {
		if b.IsDefault {
			resp.DefaultBoardID = b.BoardID
		}
	}
	return c.JSON(resp)
}

type createBoardRequest struct {
	Name        string `json:"name" validate:"required,max=180"`
	Description string `json:"description" validate:"max=500"`
	Privacy     string `json:"privacy" validate:"omitempty,oneof=public secret"`
}

// CreateBoard godoc
// @Summary      Create a Pinterest board
// @Description  Creates a board on a connected Pinterest account and returns it.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path  string              true  "Social account id"
// @Param        body  body  createBoardRequest  true  "Board"
// @Success      201  {object}  models.SocialAccountBoard
// @Failure      400  {object}  map[string]string  "not_pinterest"
// @Failure      404  {object}  map[string]string  "account_not_found"
// @Failure      409  {object}  map[string]string  "board_name_taken | reconnect_required"
// @Failure      502  {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/accounts/{id}/boards [post]
func (h *ZernioHandler) CreateBoard(c *fiber.Ctx) error {
	if err := h.boardsEnabled(); err != nil {
		return err
	}
	var req createBoardRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	account, err := h.activeAccount(c)
	if err != nil {
		return err
	}
	board, err := h.boards.Create(reqCtx(c), account, strings.TrimSpace(req.Name), strings.TrimSpace(req.Description), req.Privacy)
	if err != nil {
		return boardError(c, err)
	}
	return c.Status(fiber.StatusCreated).JSON(board)
}

type setDefaultBoardRequest struct {
	BoardID string `json:"boardId" validate:"required"`
}

// SetDefaultBoard godoc
// @Summary      Set a Pinterest account's default board
// @Description  Pins from this account go to the default board unless the post
// @Description  or its campaign names another.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path  string                  true  "Social account id"
// @Param        body  body  setDefaultBoardRequest  true  "Board"
// @Success      200  {object}  models.SocialAccountBoard
// @Failure      400  {object}  map[string]string  "not_pinterest"
// @Failure      404  {object}  map[string]string  "account_not_found | board_not_found"
// @Failure      409  {object}  map[string]string  "reconnect_required"
// @Failure      502  {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/accounts/{id}/boards/default [put]
func (h *ZernioHandler) SetDefaultBoard(c *fiber.Ctx) error {
	if err := h.boardsEnabled(); err != nil {
		return err
	}
	var req setDefaultBoardRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	account, err := h.activeAccount(c)
	if err != nil {
		return err
	}
	board, err := h.boards.SetDefault(reqCtx(c), account, req.BoardID)
	if err != nil {
		return boardError(c, err)
	}
	return c.JSON(board)
}

type accountSettingsRequest struct {
	TagLinks *bool `json:"tagLinks"`
}

type accountSettingsResponse struct {
	TagLinks bool `json:"tagLinks"`
}

func settingsResponse(s models.SocialAccountSettings) accountSettingsResponse {
	return accountSettingsResponse{TagLinks: s.TagsLinks()}
}

// UpdateAccountSettings godoc
// @Summary      Update a social account's settings
// @Description  tagLinks adds UTM parameters to the destination links sent with
// @Description  this account's posts. Fields left out keep their value.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path  string                  true  "Social account id"
// @Param        body  body  accountSettingsRequest  true  "Settings"
// @Success      200  {object}  accountSettingsResponse
// @Failure      404  {object}  map[string]string  "account_not_found"
// @Router       /api/integrations/zernio/accounts/{id}/settings [put]
func (h *ZernioHandler) UpdateAccountSettings(c *fiber.Ctx) error {
	var req accountSettingsRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_body")
	}
	account, err := h.activeAccount(c)
	if err != nil {
		return err
	}
	s := account.Settings
	if req.TagLinks != nil {
		s.TagLinks = req.TagLinks
	}
	ok, err := h.accounts.UpdateSettings(reqCtx(c), account.ID, s)
	if err != nil {
		return err
	}
	if !ok {
		return fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}
	return c.JSON(settingsResponse(s))
}

// recordConnectDefault stores the board picked at connect as the new
// account's default. Best effort: the connect itself already succeeded. ctx
// carries the connect session's tenant.
func (h *ZernioHandler) recordConnectDefault(ctx context.Context, platform, accountID string, target zernio.ConnectTarget) {
	if h.boards == nil || platform != pinterestboards.Platform || target.Kind != zernio.KindBoard {
		return
	}
	if accountID == "" {
		slog.WarnContext(ctx, "pinterest connect: no account id in the select answer; default board not recorded",
			logging.AttrComponent, "zernio")
		return
	}
	if err := h.boards.RecordConnectDefault(ctx, accountID, target); err != nil {
		slog.WarnContext(ctx, "pinterest connect: default board not recorded",
			logging.AttrComponent, "zernio", "account_id", accountID, logging.AttrError, err)
	}
}
