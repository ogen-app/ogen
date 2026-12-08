package handlers

import (
	"errors"
	"net/http"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/post_actions/liveedit"
)

// WithLiveEdit enables editing and deleting live posts (Telegram).
func (h *PostsHandler) WithLiveEdit(svc *liveedit.Service) *PostsHandler {
	h.liveEdit = svc
	return h
}

func (h *PostsHandler) registerLiveEdit(g fiber.Router) {
	g.Post("/:id/live-edit", h.auth, h.LiveEdit)
	g.Post("/:id/unpublish", h.auth, h.Unpublish)
}

type liveEditRequest struct {
	// Content is the new text, as the editor's Markdown.
	Content string `json:"content"`
}

// LiveEdit godoc
// @Summary      Edit a live post
// @Description  Changes the text of a published Telegram post in its chat
// @Description  (the caption, for a media post) and keeps it as the post's
// @Description  text. Saves a version before and after.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string           true  "Post id"
// @Param        body  body      liveEditRequest  true  "New text"
// @Success      200   {object}  models.Post
// @Failure      409   {object}  map[string]string  "post_not_live or already_unpublished"
// @Failure      422   {object}  map[string]string  "live_edit_unsupported, live_edit_unchanged, live_edit_empty or max_content_chars"
// @Failure      502   {object}  map[string]string  "live_edit_failed"
// @Router       /api/posts/{id}/live-edit [post]
func (h *PostsHandler) LiveEdit(c *fiber.Ctx) error {
	if h.liveEdit == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "live edit is not configured")
	}
	var req liveEditRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	post, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	if err := h.liveEdit.Edit(reqCtx(c), post, req.Content); err != nil {
		return liveEditError(c, err, "live_edit_failed")
	}
	h.recordActivity(c, "post_live_edited", activity.WithEntity("post", post.ID))
	h.decorateCover(c, post)
	return c.JSON(post)
}

// Unpublish godoc
// @Summary      Delete a live post from its chat
// @Description  Deletes a published Telegram post from its chat, within 48
// @Description  hours of sending. The post stays published in Ogen, with
// @Description  unpublished_at set.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post id"
// @Success      200  {object}  models.Post
// @Failure      409  {object}  map[string]string  "post_not_live, already_unpublished or unpublish_window_passed"
// @Failure      422  {object}  map[string]string  "live_edit_unsupported"
// @Failure      502  {object}  map[string]string  "unpublish_failed"
// @Router       /api/posts/{id}/unpublish [post]
func (h *PostsHandler) Unpublish(c *fiber.Ctx) error {
	if h.liveEdit == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "live edit is not configured")
	}
	post, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	if err := h.liveEdit.Unpublish(reqCtx(c), post); err != nil {
		return liveEditError(c, err, "unpublish_failed")
	}
	h.recordActivity(c, "post_unpublished", activity.WithEntity("post", post.ID))
	h.decorateCover(c, post)
	return c.JSON(post)
}

func liveEditError(c *fiber.Ctx, err error, upstreamCode string) error {
	if e, ok := errors.AsType[*liveedit.TooLongError](err); ok {
		return rejectCoded(c, fiber.StatusUnprocessableEntity, e.Error(), "the text is over the post's limit",
			fiber.Map{"limit": e.Limit, "length": e.Length})
	}
	switch {
	case errors.Is(err, liveedit.ErrNotLive), errors.Is(err, liveedit.ErrAlreadyUnpublished), errors.Is(err, liveedit.ErrWindowPassed),
		errors.Is(err, liveedit.ErrMovedOn):
		return rejectCoded(c, fiber.StatusConflict, err.Error(), err.Error(), nil)
	case errors.Is(err, liveedit.ErrUnsupported), errors.Is(err, liveedit.ErrUnchanged), errors.Is(err, liveedit.ErrEmpty):
		return rejectCoded(c, fiber.StatusUnprocessableEntity, err.Error(), err.Error(), nil)
	}
	if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
		return rejectCoded(c, http.StatusBadGateway, upstreamCode, apiErr.Message, nil)
	}
	return err
}
