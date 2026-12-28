package handlers

import (
	"errors"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/restore"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
)

// PostActionsHandler owns the post derivation actions — clone (duplicate
// a post as a new draft), restore (roll a post back to an earlier
// version) and thread split (break a long post into a thread). Split out
// of the PostsHandler god-object: a focused handler over the action
// services, each nil-disabling its endpoint with a 503.
type PostActionsHandler struct {
	repo       repository.PostRepository
	cloneSvc   *clone.Service
	restoreSvc *restore.Service
	splitSvc   *threadsplit.Service
	// adaptSvc adapts a post to several platforms; nil answers 503.
	adaptSvc *adapt.Service
	activity *activity.Recorder
	auth     fiber.Handler
	// avatars mints the returned post's account picture link; the zero value
	// mints none.
	avatars avatarLinks
}

// NewPostActionsHandler wires the clone, restore and thread split
// endpoints. cloneSvc / restoreSvc / splitSvc are optional — a nil one
// leaves its endpoint at 503. activity nil is a no-op.
func NewPostActionsHandler(
	repo repository.PostRepository,
	cloneSvc *clone.Service,
	restoreSvc *restore.Service,
	splitSvc *threadsplit.Service,
	activityRec *activity.Recorder,
	auth fiber.Handler,
) *PostActionsHandler {
	return &PostActionsHandler{
		repo:       repo,
		cloneSvc:   cloneSvc,
		restoreSvc: restoreSvc,
		splitSvc:   splitSvc,
		activity:   activityRec,
		auth:       auth,
	}
}

// WithAvatarLinks makes a returned post's account link to the stored copy of
// its picture; without it the account's avatar_url is empty.
func (h *PostActionsHandler) WithAvatarLinks(store storage.Storage, publicRead bool) *PostActionsHandler {
	h.avatars = avatarLinks{store: store, publicRead: publicRead}
	return h
}

func (h *PostActionsHandler) Register(app *fiber.App) {
	app.Post("/api/posts/:id/clone", h.auth, h.Clone)
	app.Post("/api/posts/:id/restore", h.auth, h.Restore)
	app.Post("/api/posts/:id/thread/split", h.auth, h.SplitThread)
	app.Post("/api/posts/:id/adapt", h.auth, h.AdaptPost)
}

// recordActivity emits a CON-125 post-category activity event with the API
// source pre-set. A private copy of the PostsHandler helper of the same name.
func (h *PostActionsHandler) recordActivity(c *fiber.Ctx, typ string, opts ...activity.Option) {
	h.activity.Record(reqCtx(c), activity.CategoryPost, typ,
		append([]activity.Option{activity.WithSource(activity.SourceAPI)}, opts...)...)
}

type cloneRequest struct {
	TargetPlatformID string `json:"target_platform_id"`
	TargetPostType   string `json:"target_post_type"`
	// TargetSocialAccountID sends the copy through another account, e.g.
	// another Telegram channel or group; "" leaves the copy without one.
	TargetSocialAccountID string  `json:"target_social_account_id"`
	Title                 *string `json:"title"`
	// Link keeps the copy with its source as an adaptation, in the source's
	// set. Omitted or false makes a copy in no set.
	Link *bool `json:"link"`
}

// Clone godoc
// @Summary      Clone post
// @Description  Duplicates a post as a new draft in the same campaign and phase, copying
// @Description  title, content, media/attachments, used assets, CTA, and audience notes.
// @Description  Attachments are deep-copied in object storage so the clone is independent
// @Description  of its source. Pass target_platform_id/target_post_type to retarget the
// @Description  clone (verbatim content — the assistant path adapts content for you).
// @Description  A post that isn't a thread, cloned with target_post_type "thread", is split
// @Description  into one: a divider line goes wherever a post ends, and its media goes on
// @Description  the first post.
// @Description  With link true the copy joins the source's set as an adaptation (the set's
// @Description  original stays the original; a source in no set becomes the original of a
// @Description  new one), keeps the source's title and records the original's version it
// @Description  was made from in adapted_from_version_id.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string        true   "Source post Sqid"
// @Param        body  body      cloneRequest  false  "Optional clone overrides"
// @Success      201   {object}  models.Post
// @Failure      400   {object}  map[string]string
// @Failure      401   {object}  map[string]string
// @Failure      404   {object}  map[string]string
// @Failure      409   {object}  map[string]string       "source_changed: the post kept changing while a linked copy was made; try again"
// @Failure      422   {object}  map[string]interface{}  "thread_too_long: the copy would split into more posts than a thread holds"
// @Failure      503   {object}  map[string]string
// @Router       /api/posts/{id}/clone [post]
func (h *PostActionsHandler) Clone(c *fiber.Ctx) error {
	if h.cloneSvc == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "clone is not available")
	}

	var req cloneRequest
	// The body is optional; only parse when one was sent so an empty
	// POST (the common "just duplicate it" case) doesn't 400.
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&req); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
	}

	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	opts := clone.DefaultOptions(session.UserID, clone.TriggerAPI)
	opts.TargetPlatformID = req.TargetPlatformID
	opts.TargetPostType = req.TargetPostType
	opts.TargetSocialAccountID = req.TargetSocialAccountID
	opts.TitleOverride = req.Title
	opts.Link = req.Link != nil && *req.Link

	res, err := h.cloneSvc.Clone(reqCtx(c), c.Params("id"), opts)
	if err != nil {
		switch {
		case errors.Is(err, clone.ErrSourceNotFound):
			return fiber.NewError(fiber.StatusNotFound, "post not found")
		case errors.Is(err, clone.ErrInvalidPlatform):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		case errors.Is(err, clone.ErrLinkUnavailable):
			return fiber.NewError(fiber.StatusServiceUnavailable, err.Error())
		case errors.Is(err, piece.ErrSourceChanged):
			return rejectCode(c, fiber.StatusConflict, "source_changed", err.Error())
		}
		if e, ok := errors.AsType[*threadsplit.TooLongError](err); ok {
			return rejectThreadTooLong(c, e)
		}
		return err
	}
	payload := map[string]any{"source_post_id": c.Params("id"), "linked": opts.Link}
	if res.Post.PieceID != nil {
		payload["piece_id"] = *res.Post.PieceID
	}
	h.recordActivity(c, "post_cloned", activity.WithEntity("post", res.Post.ID), activity.WithPayload(payload))
	// Re-read so the copy carries its campaign, platform and set.
	created, err := h.repo.GetByID(reqCtx(c), res.Post.ID)
	if err != nil {
		return err
	}
	h.avatars.decoratePosts(reqCtx(c), created)
	return c.Status(fiber.StatusCreated).JSON(created)
}

type restoreRequest struct {
	VersionNumber int `json:"version_number"`
}

// Restore godoc
// @Summary      Restore post to a version
// @Description  Restore is non-destructive: the target version's content is
// @Description  copied into a brand-new version that becomes the new HEAD, so
// @Description  the full history is preserved and the restore is itself
// @Description  reversible. If the live post has unsnapshotted edits, they are
// @Description  auto-saved as a version first so nothing is lost. A version
// @Description  saved with a post type (by a split into a thread, a clone, or a
// @Description  restore) brings that type back too, while the post's platform
// @Description  offers it, and a thread's posts are split again from the restored
// @Description  body. Restoring to the version that already matches the current
// @Description  content and post type is a no-op.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string          true  "Post Sqid"
// @Param        body  body      restoreRequest  true  "Target version"
// @Success      200   {object}  map[string]interface{}
// @Failure      400   {object}  map[string]string
// @Failure      401   {object}  map[string]string
// @Failure      404   {object}  map[string]string
// @Failure      503   {object}  map[string]string
// @Router       /api/posts/{id}/restore [post]
func (h *PostActionsHandler) Restore(c *fiber.Ctx) error {
	if h.restoreSvc == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "restore is not available")
	}
	var req restoreRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if req.VersionNumber <= 0 {
		return fiber.NewError(fiber.StatusBadRequest, "version_number is required and must be positive")
	}

	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	res, err := h.restoreSvc.Restore(reqCtx(c), c.Params("id"), restore.Options{
		Actor:         session.UserID,
		Trigger:       restore.TriggerAPI,
		VersionNumber: req.VersionNumber,
	})
	if err != nil {
		switch {
		case errors.Is(err, restore.ErrPostNotFound):
			return fiber.NewError(fiber.StatusNotFound, "post not found")
		case errors.Is(err, restore.ErrVersionNotFound):
			return fiber.NewError(fiber.StatusNotFound, "version not found")
		case errors.Is(err, restore.ErrNotEditable):
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		return err
	}

	// Re-fetch so the response carries a fully hydrated post (campaign /
	// platform / assets), matching the Update handler's contract.
	updated, err := h.repo.GetByID(reqCtx(c), c.Params("id"))
	if err != nil {
		return err
	}
	h.avatars.decoratePosts(reqCtx(c), updated)
	h.recordActivity(c, "post_restored",
		activity.WithEntity("post", c.Params("id")),
		activity.WithPayload(map[string]any{
			"restored_from_version": res.RestoredFromVersion,
			"new_version_number":    res.NewVersionNumber,
			"no_op":                 res.NoOp,
		}),
	)
	return c.JSON(fiber.Map{
		"post":                  updated,
		"restored_from_version": res.RestoredFromVersion,
		"new_version_number":    res.NewVersionNumber,
		"auto_snapshot_created": res.AutoSnapshotCreated,
		"no_op":                 res.NoOp,
	})
}

// Codes for a thread split that can't be made, so the client can tell them
// apart: thread_too_long is where it offers to rewrite the post as a thread.
const (
	codePostLocked        = "post_locked"
	codeAlreadyThread     = "already_thread"
	codePostChanged       = "post_changed"
	codeNoBody            = "no_body"
	codeNoPostType        = "no_post_type"
	codeThreadUnsupported = "thread_unsupported"
	codeFitsOnePost       = "fits_one_post"
	codeThreadTooLong     = "thread_too_long"
)

func rejectThreadTooLong(c *fiber.Ctx, e *threadsplit.TooLongError) error {
	return rejectCoded(c, fiber.StatusUnprocessableEntity, codeThreadTooLong, e.Error(),
		fiber.Map{"posts": e.Posts, "max_posts": e.Max})
}

// splitThreadResponse is the thread a split made, and the version that
// undoes it.
type splitThreadResponse struct {
	Post *models.Post `json:"post"`
	// Posts is how many posts the thread holds.
	Posts int `json:"posts"`
	// PreviousVersionNumber is the version holding the post as it was;
	// POST /api/posts/:id/restore with it undoes the split.
	PreviousVersionNumber int `json:"previous_version_number"`
	// VersionNumber is the version holding the thread.
	VersionNumber int `json:"version_number"`
	// MediaOnFirstPost is how many attachments went on the first post: all
	// of them.
	MediaOnFirstPost int `json:"media_on_first_post"`
}

// SplitThread godoc
// @Summary      Split a post into a thread
// @Description  Breaks a long post into a thread, keeping every word: a divider line
// @Description  ("***") goes wherever a post ends — between paragraphs, then sentences,
// @Description  then words — and the post becomes a thread. Divider lines already in the
// @Description  body stay; only a post still over the platform's limit is split further.
// @Description  Media goes on the first post. The post as it was is kept as a version
// @Description  with its type, so restoring previous_version_number undoes the split.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  splitThreadResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string
// @Failure      409  {object}  map[string]string       "post_locked, already_thread or post_changed"
// @Failure      422  {object}  map[string]interface{}  "no_body, no_post_type, thread_unsupported, fits_one_post, or thread_too_long with posts and max_posts"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/thread/split [post]
func (h *PostActionsHandler) SplitThread(c *fiber.Ctx) error {
	if h.splitSvc == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "thread split is not available")
	}
	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	res, err := h.splitSvc.Split(reqCtx(c), c.Params("id"), threadsplit.Options{
		Actor:   session.UserID,
		Trigger: threadsplit.TriggerAPI,
	})
	if err != nil {
		return rejectSplit(c, err)
	}

	// Re-fetch so the response carries a fully hydrated post, as restore does.
	updated, err := h.repo.GetByID(reqCtx(c), c.Params("id"))
	if err != nil {
		return err
	}
	h.avatars.decoratePosts(reqCtx(c), updated)
	h.recordActivity(c, "post_split_into_thread",
		activity.WithEntity("post", updated.ID),
		activity.WithPayload(map[string]any{
			"posts":                   res.Posts,
			"previous_version_number": res.PreviousVersionNumber,
			"version_number":          res.VersionNumber,
		}),
	)
	return c.JSON(splitThreadResponse{
		Post:                  updated,
		Posts:                 res.Posts,
		PreviousVersionNumber: res.PreviousVersionNumber,
		VersionNumber:         res.VersionNumber,
		MediaOnFirstPost:      res.MediaOnFirstPost,
	})
}

func rejectSplit(c *fiber.Ctx, err error) error {
	if e, ok := errors.AsType[*threadsplit.TooLongError](err); ok {
		return rejectThreadTooLong(c, e)
	}
	for _, r := range []struct {
		err    error
		status int
		code   string
	}{
		{threadsplit.ErrNotEditable, fiber.StatusConflict, codePostLocked},
		{threadsplit.ErrAlreadyThread, fiber.StatusConflict, codeAlreadyThread},
		{threadsplit.ErrPostChanged, fiber.StatusConflict, codePostChanged},
		{threadsplit.ErrNoBody, fiber.StatusUnprocessableEntity, codeNoBody},
		{threadsplit.ErrNoPostType, fiber.StatusUnprocessableEntity, codeNoPostType},
		{threadsplit.ErrThreadsUnsupported, fiber.StatusUnprocessableEntity, codeThreadUnsupported},
		{threadsplit.ErrFitsOnePost, fiber.StatusUnprocessableEntity, codeFitsOnePost},
	} {
		if errors.Is(err, r.err) {
			return rejectCoded(c, r.status, r.code, err.Error(), nil)
		}
	}
	if errors.Is(err, threadsplit.ErrPostNotFound) {
		return fiber.NewError(fiber.StatusNotFound, "post not found")
	}
	return err
}
