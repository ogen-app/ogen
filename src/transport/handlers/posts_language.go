package handlers

import (
	"context"
	"errors"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/language"
	"github.com/ogen-app/ogen/src/genkit/flows/post_assistant"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/usage"
)

// PostReviser rewrites a post by an instruction and saves the result as a
// version, as the post assistant's writer does.
type PostReviser func(ctx context.Context, postID, instruction, note string) (*post_assistant.Revision, error)

// PostLanguageHandler owns the endpoints that act on a post's language:
// keeping a language that isn't the campaign's, and translating the post.
type PostLanguageHandler struct {
	repo      repository.PostRepository
	languages repository.PostLanguageRepository
	revise    PostReviser
	isReady   func() bool
	auth      fiber.Handler
}

// NewPostLanguageHandler wires the post language endpoints. revise nil, or
// isReady reporting false, leaves translate at 503; isReady nil means ready.
func NewPostLanguageHandler(repo repository.PostRepository, languages repository.PostLanguageRepository, revise PostReviser, isReady func() bool, auth fiber.Handler) *PostLanguageHandler {
	return &PostLanguageHandler{repo: repo, languages: languages, revise: revise, isReady: isReady, auth: auth}
}

func (h *PostLanguageHandler) Register(app *fiber.App) {
	app.Put("/api/posts/:id/language", h.auth, h.SetLanguage)
	app.Post("/api/posts/:id/translate", h.auth, h.Translate)
}

type postLanguageRequest struct {
	// Keep true keeps the post's current language although it isn't the
	// campaign's; false clears that choice.
	Keep bool `json:"keep"`
}

// SetLanguage godoc
// @Summary      Keep or stop keeping a post's language
// @Description  With keep true, records the post's current language as the
// @Description  one its owner keeps, which quiets Post quality's language
// @Description  mismatch until the body changes to another language. With
// @Description  keep false, clears it.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path  string               true  "Post ID"
// @Param        body  body  postLanguageRequest  true  "Keep or clear"
// @Success      200  {object}  models.Post
// @Failure      400  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Router       /api/posts/{id}/language [put]
func (h *PostLanguageHandler) SetLanguage(c *fiber.Ctx) error {
	if h.languages == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "post language is not available")
	}
	var req postLanguageRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	post, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	kept := ""
	if req.Keep {
		kept = post.Language
	}
	found, err := h.languages.SetLanguageKept(reqCtx(c), post.ID, kept)
	if err != nil {
		return err
	}
	if !found {
		return fiber.NewError(fiber.StatusNotFound, "post not found")
	}
	post.LanguageKept = kept
	return c.JSON(post)
}

type translatePostRequest struct {
	// Language is the ISO 639-1 code to translate into.
	Language string `json:"language"`
}

// Translate godoc
// @Summary      Translate a post
// @Description  Rewrites the post in another language with the post
// @Description  assistant's writer, keeping its structure, hashtags, mentions
// @Description  and links, and saves the translation as a new version. A
// @Description  submitted post is locked (409).
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path  string                true  "Post ID"
// @Param        body  body  translatePostRequest  true  "Target language"
// @Success      200  {object}  models.Post
// @Failure      400  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Failure      409  {object}  map[string]string
// @Failure      422  {object}  map[string]string
// @Failure      402  {object}  map[string]string  "usage_limit_exceeded: the workspace's AI spend cap is reached"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/translate [post]
func (h *PostLanguageHandler) Translate(c *fiber.Ctx) error {
	var req translatePostRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	code, ok := language.Normalize(req.Language)
	if !ok || code == "" {
		return rejectCode(c, fiber.StatusUnprocessableEntity, "unsupported_language", "language must be one of the supported languages")
	}
	if h.revise == nil || h.languages == nil || (h.isReady != nil && !h.isReady()) {
		return fiber.NewError(fiber.StatusServiceUnavailable, "translation is not available")
	}
	post, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	if post.Status.IsSubmitted() {
		return submittedLockError(post.Status)
	}
	target, _ := language.Lookup(code)
	instruction := "Translate this post into " + language.PromptName(code) +
		". Keep the meaning, structure, line breaks, hashtags, mentions and links; adapt idioms."
	// A rewrite whose version couldn't be saved is on the post all the same.
	if _, err := h.revise(reqCtx(c), post.ID, instruction, "Translated to "+target.Name); err != nil && !errors.Is(err, post_assistant.ErrVersionNotSaved) {
		if limit, ok := errors.AsType[*usage.LimitExceededError](err); ok {
			return rejectCode(c, fiber.StatusPaymentRequired, "usage_limit_exceeded", limit.Error())
		}
		return err
	}
	updated, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	// Keyed on the translated body, so an edit landing meanwhile keeps its
	// own language until it is assessed.
	wrote, err := h.languages.SetLanguage(reqCtx(c), post.ID, code, updated.Content)
	if err != nil {
		return err
	}
	if wrote {
		updated.Language = code
	}
	return c.JSON(updated)
}
