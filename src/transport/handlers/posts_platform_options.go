package handlers

import (
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
)

// WithAccess refuses posts on platforms the workspace may not use.
func (h *PostsHandler) WithAccess(access *platformaccess.Checker) *PostsHandler {
	h.access = access
	return h
}

// rejectHiddenPlatform answers 400 when a post is moved onto a platform the
// workspace can't see (disabled, or limited to other tenant groups), and
// reports whether it answered. A post keeping its platform is never refused,
// so posts already on a platform that is later hidden stay editable.
func (h *PostsHandler) rejectHiddenPlatform(c *fiber.Ctx, platformID, currentID string) (bool, error) {
	if h.access == nil || platformID == "" || platformID == currentID {
		return false, nil
	}
	p, err := h.platformRepo.GetByID(reqCtx(c), platformID)
	if err != nil {
		return false, nil // the existing platform checks answer a missing one
	}
	ok, err := h.access.Visible(reqCtx(c), p)
	if err != nil {
		return true, err
	}
	if !ok {
		return true, fiber.NewError(fiber.StatusBadRequest, "platform not found")
	}
	return false, nil
}

// rejectPlatformOptions answers 422 when a post's platform options don't fit
// its platform or account, and reports whether it answered.
func (h *PostsHandler) rejectPlatformOptions(c *fiber.Ctx, platformID, accountID string, o *models.PlatformOptions) (bool, error) {
	if o.IsZero() {
		return false, nil
	}
	zernioID := ""
	if platformID != "" {
		p, err := h.platformRepo.GetByID(reqCtx(c), platformID)
		if err == nil {
			zernioID = p.ZernioID
		}
	}
	chatType := ""
	if o.MessageThreadID > 0 && accountID != "" && h.db != nil {
		var acct models.SocialAccount
		err := h.db.NewSelect().Model(&acct).Column("chat_type").Where("sa.id = ?", accountID).Scan(reqCtx(c))
		if err == nil {
			chatType = acct.ChatType
		}
	}
	err := platforms.ValidateOptions(zernioID, chatType, o)
	switch {
	case err == nil:
		return false, nil
	case errors.Is(err, platforms.ErrTopicNeedsGroup):
		return true, rejectCoded(c, fiber.StatusUnprocessableEntity, err.Error(),
			"a forum topic needs a Telegram supergroup account", nil)
	default:
		return true, rejectCoded(c, fiber.StatusUnprocessableEntity, platforms.ErrOptionUnsupported.Error(),
			"the post's platform doesn't take these options", nil)
	}
}

// telegramTopic is a forum topic the workspace has posted to.
type telegramTopic struct {
	ID         int       `json:"id"           bun:"id"`
	Name       string    `json:"name"         bun:"name"`
	LastUsedAt time.Time `json:"last_used_at" bun:"last_used_at"`
}

// TelegramTopics godoc
// @Summary      Forum topics used with a Telegram account
// @Description  The topics this workspace's posts on the account have used,
// @Description  newest first. Telegram doesn't let apps list a group's topics.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Social account id"
// @Success      200  {array}   telegramTopic
// @Router       /api/social-accounts/{id}/telegram-topics [get]
func (h *PostsHandler) TelegramTopics(c *fiber.Ctx) error {
	topics := []telegramTopic{}
	if h.db == nil {
		return c.JSON(topics)
	}
	err := h.db.NewSelect().Model((*models.Post)(nil)).
		ColumnExpr("(po.platform_options->>'message_thread_id')::int AS id").
		ColumnExpr("(array_agg(COALESCE(po.platform_options->>'message_thread_name', '') ORDER BY po.updated_at DESC))[1] AS name").
		ColumnExpr("max(po.updated_at) AS last_used_at").
		Where("po.social_account_id = ?", c.Params("id")).
		Where("(po.platform_options->>'message_thread_id') IS NOT NULL").
		GroupExpr("1").
		OrderExpr("last_used_at DESC").
		Limit(50).
		Scan(reqCtx(c), &topics)
	if err != nil {
		return err
	}
	return c.JSON(topics)
}
