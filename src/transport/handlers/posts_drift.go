package handlers

import (
	"cmp"
	"errors"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
)

// WithDrift enables showing, carrying over and keeping an adaptation's drift
// from its original.
func (h *PostsHandler) WithDrift(svc *drift.Service) *PostsHandler {
	h.drift = svc
	return h
}

func (h *PostsHandler) registerDrift(g fiber.Router) {
	g.Get("/:id/original-diff", h.auth, h.OriginalDiff)
	g.Post("/:id/keep", h.auth, h.KeepAdaptation)
	g.Post("/:id/carry-over", h.auth, h.CarryOver)
}

// Codes of the drift endpoints' rejections.
const (
	codeNotBehind            = "not_behind"
	codeIsOriginal           = "is_original"
	codePublished            = "published"
	codeScheduled            = "scheduled"
	codeVersionNotOfOriginal = "version_not_of_original"
)

// rejectDrift answers the drift endpoints' expected failures with their codes.
func rejectDrift(c *fiber.Ctx, err error) error {
	if limit, ok := errors.AsType[*usage.LimitExceededError](err); ok {
		return rejectCode(c, fiber.StatusPaymentRequired, "usage_limit_exceeded", limit.Error())
	}
	switch {
	case errors.Is(err, drift.ErrPostNotFound):
		return rejectCode(c, fiber.StatusNotFound, codePostNotFound, "post not found")
	case errors.Is(err, drift.ErrNotInPiece):
		return rejectCode(c, fiber.StatusNotFound, codeNotInPiece, "the post is not in a set")
	case errors.Is(err, drift.ErrNotBehind):
		return rejectCode(c, fiber.StatusConflict, codeNotBehind, err.Error())
	case errors.Is(err, drift.ErrIsOriginal):
		return rejectCode(c, fiber.StatusConflict, codeIsOriginal, err.Error())
	case errors.Is(err, drift.ErrPublished):
		return rejectCode(c, fiber.StatusConflict, codePublished, err.Error())
	case errors.Is(err, drift.ErrScheduled):
		return rejectCode(c, fiber.StatusConflict, codeScheduled, err.Error())
	case errors.Is(err, drift.ErrVersionNotOfOriginal):
		return rejectCode(c, fiber.StatusUnprocessableEntity, codeVersionNotOfOriginal, err.Error())
	case errors.Is(err, drift.ErrCarrierUnavailable):
		return fiber.NewError(fiber.StatusServiceUnavailable, err.Error())
	}
	return err
}

// lineChange is a run of lines the original changed: the lines it had and
// the lines it has.
type lineChange struct {
	Before []string `json:"before"`
	After  []string `json:"after"`
	// Paragraph is the 1-based paragraph (a run of non-blank lines) of the
	// original's current text where After starts; null for lines removed
	// and for a text too long to compare by lines.
	Paragraph *int `json:"paragraph" extensions:"x-nullable"`
}

// diffAuthor is the member who last changed the original's text.
type diffAuthor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type originalDiffResponse struct {
	FromVersionID string `json:"from_version_id"`
	// ToVersionID is the original's latest version when it holds its current
	// text; null otherwise.
	ToVersionID *string `json:"to_version_id" extensions:"x-nullable"`
	// ChangedBy is the member who last changed the original's text; null
	// when none is known or they were removed from the workspace.
	ChangedBy *diffAuthor  `json:"changed_by" extensions:"x-nullable"`
	Diff      []lineChange `json:"diff"`
}

// OriginalDiff godoc
// @Summary      What changed in the original
// @Description  Every change of the original's text since the version this adaptation was
// @Description  made from, as runs of lines before and after, each with the paragraph of the
// @Description  original it starts at, and the member who last changed the text. Writes
// @Description  nothing.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  originalDiffResponse
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      409  {object}  map[string]string  "not_behind"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/original-diff [get]
func (h *PostsHandler) OriginalDiff(c *fiber.Ctx) error {
	if h.drift == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	d, err := h.drift.Diff(reqCtx(c), c.Params("id"))
	if err != nil {
		return rejectDrift(c, err)
	}
	out := originalDiffResponse{FromVersionID: d.FromVersionID, ToVersionID: d.ToVersionID, Diff: make([]lineChange, len(d.Changes))}
	for i, ch := range d.Changes {
		out.Diff[i] = lineChange{Before: ch.Before, After: ch.After, Paragraph: ch.Paragraph}
	}
	if d.ChangedBy != nil {
		out.ChangedBy = &diffAuthor{ID: d.ChangedBy.UserID, Name: d.ChangedBy.Name}
	}
	return c.JSON(out)
}

// KeepAdaptation godoc
// @Summary      Keep an adaptation as it is
// @Description  Records that the adaptation stays as it is: it is in step with its original's
// @Description  current text from now on. Its content is not touched. A post that isn't
// @Description  behind its original is refused with not_behind.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  models.Post
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      409  {object}  map[string]string  "is_original, published or not_behind"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/keep [post]
func (h *PostsHandler) KeepAdaptation(c *fiber.Ctx) error {
	if h.drift == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	id := c.Params("id")
	if err := h.drift.Keep(reqCtx(c), id, cmp.Or(actorID(c), models.ActorSystem)); err != nil {
		return rejectDrift(c, err)
	}
	post, err := h.repo.GetByID(reqCtx(c), id)
	if err != nil {
		return err
	}
	h.recordActivity(c, "post_adaptation_kept", activity.WithEntity("post", id))
	h.decorateCover(c, post)
	return c.JSON(post)
}

type carryOverResponse struct {
	// Content is the adaptation's text with the change carried over; not
	// saved.
	Content string `json:"content"`
	// ThreadSegments are Content's posts for a thread.
	ThreadSegments models.ThreadSegments `json:"thread_segments,omitempty"`
	FromVersionID  string                `json:"from_version_id"`
	// ToVersionID is the version of the original the proposal is in step
	// with: send it as caught_up_to_version_id with the first save.
	ToVersionID string `json:"to_version_id"`
}

// CarryOver godoc
// @Summary      Carry the original's change over
// @Description  The writer carries only what changed in the original since this adaptation's
// @Description  version into it, in its own wording and within its platform's limits. Nothing
// @Description  is saved: saving the proposal with caught_up_to_version_id marks it in step.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  carryOverResponse
// @Failure      402  {object}  map[string]string  "usage_limit_exceeded"
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      409  {object}  map[string]string  "published, scheduled or not_behind"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/carry-over [post]
func (h *PostsHandler) CarryOver(c *fiber.Ctx) error {
	if h.drift == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	id := c.Params("id")
	p, err := h.drift.CarryOver(reqCtx(c), id, cmp.Or(actorID(c), models.ActorSystem))
	if err != nil {
		return rejectDrift(c, err)
	}
	h.recordActivity(c, "post_carry_over_proposed", activity.WithEntity("post", id))
	return c.JSON(carryOverResponse{Content: p.Content, ThreadSegments: p.ThreadSegments, FromVersionID: p.FromVersionID, ToVersionID: p.ToVersionID})
}

// checkCaughtUp refuses a PUT's caught_up_to_version_id without drift; the
// version itself is checked under the set's lock in the edit's transaction.
// done reports a response already written.
func (h *PostsHandler) checkCaughtUp(c *fiber.Ctx, _ string, versionID *string) (bool, error) {
	if versionID != nil && h.drift == nil {
		return true, fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	return false, nil
}
