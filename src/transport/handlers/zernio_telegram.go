package handlers

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/connectlink"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
	"github.com/ogen-app/ogen/src/usecase/telegramconnect"
)

const telegramZernioID = "telegram"

// WithTelegram enables the Telegram connect endpoints. botUsername is the bot
// users add as an admin ("" = Zernio's default).
func (h *ZernioHandler) WithTelegram(chats telegramChats, codes repository.TelegramCodeSessionRepository, botUsername string) *ZernioHandler {
	h.telegramChats = chats
	h.telegramCodes = codes
	h.telegramBot = botUsername
	return h
}

// WithAccess limits connects to the platforms each workspace may use.
func (h *ZernioHandler) WithAccess(access *platformaccess.Checker) *ZernioHandler {
	h.access = access
	return h
}

func (h *ZernioHandler) registerTelegram(g fiber.Router) {
	g.Get("/connect/telegram", h.TelegramConnectInfo)
	g.Post("/connect/telegram", h.TelegramConnectDirect)
	g.Post("/connect/telegram/code", h.TelegramConnectCode)
	g.Get("/connect/telegram/code/:id", h.TelegramConnectCodeStatus)
}

func (h *ZernioHandler) telegramService() *telegramconnect.Service {
	svc := &telegramconnect.Service{
		Zernio: h.integ.Client,
		Prepare: &connectlink.Service{
			Integration:  h.integ,
			Bootstrapper: h.bootstrapper,
			Settings:     h.settings,
		},
		Chats:        h.telegramChats,
		Sessions:     h.telegramCodes,
		NewSessionID: newConnectSessionID,
		BotUsername:  h.telegramBot,
	}
	return svc
}

// telegramAvailable checks the workspace may connect Telegram: the platform is
// in the catalog, visible to the workspace and connects through the bot.
func (h *ZernioHandler) telegramAvailable(ctx context.Context) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	p, err := h.platforms.GetByZernioID(ctx, telegramZernioID)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	ok, err := h.access.Visible(ctx, p)
	if err != nil {
		return err
	}
	if !ok || p.ConnectMode != models.ConnectModeTelegramBot {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	return nil
}

type telegramInfoResponse struct {
	BotUsername string `json:"bot_username"`
}

// TelegramConnectInfo godoc
// @Summary      Telegram connect details
// @Description  The bot a workspace makes an admin of its channel or group.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  telegramInfoResponse
// @Failure      400  {object}  map[string]string  "invalid_platform"
// @Router       /api/integrations/zernio/connect/telegram [get]
func (h *ZernioHandler) TelegramConnectInfo(c *fiber.Ctx) error {
	if err := h.telegramAvailable(reqCtx(c)); err != nil {
		return err
	}
	return c.JSON(telegramInfoResponse{BotUsername: h.telegramService().Bot()})
}

type telegramDirectRequest struct {
	// Chat is "@username", "username", "t.me/username" or a numeric chat id.
	Chat string `json:"chat" validate:"required,max=200"`
}

type telegramAccountResponse struct {
	Account *telegramconnect.Account `json:"account"`
}

// TelegramConnectDirect godoc
// @Summary      Connect a Telegram chat by username
// @Description  Connects a channel or group the bot is already an admin of.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body      telegramDirectRequest  true  "Chat"
// @Success      200   {object}  telegramAccountResponse
// @Failure      400   {object}  map[string]string  "invalid_platform or invalid_chat"
// @Failure      422   {object}  map[string]string  "telegram_bot_not_admin"
// @Failure      429   {object}  map[string]string  "rate_limited"
// @Router       /api/integrations/zernio/connect/telegram [post]
func (h *ZernioHandler) TelegramConnectDirect(c *fiber.Ctx) error {
	var req telegramDirectRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	hold, err := h.telegramGate(c)
	if err != nil {
		return err
	}
	acct, err := h.telegramService().Direct(reqCtx(c), req.Chat)
	if err != nil {
		return telegramConnectError(err)
	}
	h.finalizeConnect(reqCtx(c))
	hold.dispatch(reqCtx(c))
	return c.JSON(telegramAccountResponse{Account: acct})
}

// TelegramConnectCode godoc
// @Summary      Start a Telegram connect with a one-time code
// @Description  Mints a 15-minute code the user sends to the bot from Telegram.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  telegramconnect.Code
// @Failure      400  {object}  map[string]string  "invalid_platform"
// @Failure      429  {object}  map[string]string  "rate_limited"
// @Router       /api/integrations/zernio/connect/telegram/code [post]
func (h *ZernioHandler) TelegramConnectCode(c *fiber.Ctx) error {
	hold, err := h.telegramGate(c)
	if err != nil {
		return err
	}
	code, err := h.telegramService().StartCode(reqCtx(c))
	if err != nil {
		return telegramConnectError(err)
	}
	h.finalizeConnect(reqCtx(c))
	hold.dispatch(reqCtx(c))
	return c.JSON(code)
}

// TelegramConnectCodeStatus godoc
// @Summary      Telegram connect code status
// @Description  pending until the bot gets the code; connected carries the account.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Code session id"
// @Success      200  {object}  telegramconnect.CodeState
// @Failure      404  {object}  map[string]string  "connection_not_found"
// @Failure      410  {object}  map[string]string  "telegram_code_expired"
// @Router       /api/integrations/zernio/connect/telegram/code/{id} [get]
func (h *ZernioHandler) TelegramConnectCodeStatus(c *fiber.Ctx) error {
	st, err := h.telegramService().PollCode(reqCtx(c), c.Params("id"))
	if err != nil {
		return telegramConnectError(err)
	}
	if st.Status == zernio.TelegramCodeConnected {
		h.finalizeConnect(reqCtx(c))
	}
	return c.JSON(st)
}

// telegramGate runs the checks every connect start shares: availability, the
// connected-accounts quota and the connect rate limit.
func (h *ZernioHandler) telegramGate(c *fiber.Ctx) (quotaHold, error) {
	if err := h.telegramAvailable(reqCtx(c)); err != nil {
		return quotaHold{}, err
	}
	var hold quotaHold
	if h.limiter != nil {
		var err error
		if hold, err = requireQuotaAmount(c, h.limiter, "connected_accounts", 1); err != nil {
			return quotaHold{}, err
		}
	}
	if allow, retryAfter := h.rateLimiter.Allow(); !allow {
		seconds := max(int(math.Ceil(retryAfter.Seconds())), 1)
		c.Set("Retry-After", strconv.Itoa(seconds))
		return quotaHold{}, fiber.NewError(fiber.StatusTooManyRequests, "rate_limited")
	}
	return hold, nil
}

func telegramConnectError(err error) error {
	switch {
	case errors.Is(err, telegramconnect.ErrInvalidChat):
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	case errors.Is(err, telegramconnect.ErrBotNotAdmin):
		return fiber.NewError(fiber.StatusUnprocessableEntity, err.Error())
	case errors.Is(err, telegramconnect.ErrCodeExpired):
		return fiber.NewError(fiber.StatusGone, err.Error())
	case errors.Is(err, telegramconnect.ErrSessionNotFound):
		return fiber.NewError(fiber.StatusNotFound, err.Error())
	}
	if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
		return fiber.NewError(http.StatusBadGateway, apiErr.Error())
	}
	return connectLinkError(err)
}

// telegramChats records the chat a Telegram account posts to.
type telegramChats = repository.TelegramChatRepository
