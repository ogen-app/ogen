package handlers

import (
	"cmp"
	"errors"
	"net/url"
	"slices"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/listquery"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/piece"
)

// WithPieces enables reading and changing a post's set: the original and its
// adaptations.
func (h *PostsHandler) WithPieces(svc *piece.Service) *PostsHandler {
	h.pieces = svc
	return h
}

func (h *PostsHandler) registerPieces(app *fiber.App, g fiber.Router) {
	g.Get("/:id/piece", h.auth, h.GetPiece)
	g.Get("/:id/piece/suggestions", h.auth, h.PieceSuggestions)
	g.Post("/:id/piece/link", h.auth, h.LinkPiece)
	g.Post("/:id/piece/detach", h.auth, h.DetachPiece)
	g.Post("/:id/piece/original", h.auth, h.MakeOriginal)
	app.Post("/api/pieces/:id/shift", h.auth, h.ShiftPiece)
}

// Codes of the set endpoints' rejections.
const (
	codePostNotFound      = "post_not_found"
	codeNotInPiece        = "not_in_piece"
	codePieceNotFound     = "piece_not_found"
	codeInvalidPostIDs    = "invalid_post_ids"
	codeSamePost          = "same_post"
	codeDifferentCampaign = "different_campaign"
	codeInAnotherPiece    = "in_another_piece"
	codeInvalidDays       = "invalid_days"
	codeNotAMember        = "not_a_member"
)

// maxLinkPosts caps the posts one link brings into a set.
const maxLinkPosts = 20

// maxShiftDays caps how far one shift moves a set, either way.
const maxShiftDays = 365

// rejectPiece answers the set endpoints' expected failures with their codes;
// any other error is returned as is.
func rejectPiece(c *fiber.Ctx, err error) error {
	if e, ok := errors.AsType[*piece.PostError](err); ok {
		extra := fiber.Map{"post_id": e.PostID}
		switch {
		case errors.Is(e, piece.ErrPostNotFound):
			return rejectCoded(c, fiber.StatusNotFound, codePostNotFound, "post not found", extra)
		case errors.Is(e, piece.ErrSamePost):
			return rejectCoded(c, fiber.StatusUnprocessableEntity, codeSamePost, e.Err.Error(), extra)
		case errors.Is(e, piece.ErrDifferentCampaign):
			return rejectCoded(c, fiber.StatusUnprocessableEntity, codeDifferentCampaign, e.Err.Error(), extra)
		case errors.Is(e, piece.ErrInAnotherPiece):
			extra["piece_id"] = e.PieceID
			return rejectCoded(c, fiber.StatusConflict, codeInAnotherPiece, e.Err.Error(), extra)
		}
	}
	switch {
	case errors.Is(err, piece.ErrPostNotFound):
		return rejectCode(c, fiber.StatusNotFound, codePostNotFound, "post not found")
	case errors.Is(err, piece.ErrNotInPiece):
		return rejectCode(c, fiber.StatusNotFound, codeNotInPiece, "the post is not in a set")
	case errors.Is(err, piece.ErrPieceNotFound):
		return rejectCode(c, fiber.StatusNotFound, codePieceNotFound, "set not found")
	case errors.Is(err, piece.ErrNotAMember):
		return rejectCode(c, fiber.StatusUnprocessableEntity, codeNotAMember, err.Error())
	case errors.Is(err, piece.ErrShiftUnavailable):
		return fiber.NewError(fiber.StatusServiceUnavailable, err.Error())
	}
	return err
}

// pieceRef is a set as GET /api/posts/:id/piece names it.
type pieceRef struct {
	ID             string    `json:"id"`
	CampaignID     string    `json:"campaign_id"`
	OriginalPostID string    `json:"original_post_id"`
	CreatedAt      time.Time `json:"created_at"`
}

type pieceResponse struct {
	Piece pieceRef `json:"piece"`
	// Posts are the set's posts in member order: scheduled first by date,
	// then unscheduled, each by creation.
	Posts []models.Post `json:"posts"`
}

// GetPiece godoc
// @Summary      Get a post's set
// @Description  Returns the set the post is in: its original and the posts adapted from
// @Description  it, as full posts in member order (scheduled first by date, then the
// @Description  unscheduled, each by creation).
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  pieceResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/piece [get]
func (h *PostsHandler) GetPiece(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	pc, ids, err := h.pieces.Get(reqCtx(c), c.Params("id"))
	if err != nil {
		return rejectPiece(c, err)
	}
	posts, err := h.postsInOrder(c, ids)
	if err != nil {
		return err
	}
	return c.JSON(pieceResponse{
		Piece: pieceRef{ID: pc.ID, CampaignID: pc.CampaignID, OriginalPostID: pc.OriginalPostID, CreatedAt: pc.CreatedAt},
		Posts: posts,
	})
}

// postsInOrder reads the posts ids names, hydrated like a list read, in the
// order of ids.
func (h *PostsHandler) postsInOrder(c *fiber.Ctx, ids []string) ([]models.Post, error) {
	posts, err := h.repo.Query(reqCtx(c), models.PostQuery{IDs: ids})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(posts, func(a, b models.Post) int {
		return slices.Index(ids, a.ID) - slices.Index(ids, b.ID)
	})
	h.decorateCovers(c, posts)
	now := time.Now().UTC()
	for i := range posts {
		decorateTelegram(&posts[i], now)
	}
	return posts, nil
}

// pieceOf answers with post postID's set as post reads carry it.
func (h *PostsHandler) pieceOf(c *fiber.Ctx, postID string) error {
	post, err := h.repo.GetByID(reqCtx(c), postID)
	if err != nil {
		return err
	}
	return c.JSON(post.Piece)
}

// pieceIDOf is the set post postID is in, for the activity log; "" when none
// or the post is gone.
func (h *PostsHandler) pieceIDOf(c *fiber.Ctx, postID string) string {
	post, err := h.repo.GetRowByID(reqCtx(c), postID)
	if err != nil || post.PieceID == nil {
		return ""
	}
	return *post.PieceID
}

type linkPieceRequest struct {
	// PostIDs are the posts to bring into the set, 1 to 20.
	PostIDs []string `json:"post_ids"`
}

// LinkPiece godoc
// @Summary      Link posts into a post's set
// @Description  Brings the posts into the set of the post in the path as adaptations of its
// @Description  original; a post in no set becomes the original of a new one. Each linked
// @Description  post records a version holding the original's current text. All or nothing:
// @Description  the first listed post that can't be linked answers its error with its
// @Description  post_id and nothing is linked. A post already in the set is left as it is.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string            true  "Post Sqid"
// @Param        body  body      linkPieceRequest  true  "Posts to link"
// @Success      200   {object}  models.PieceSummary
// @Failure      400   {object}  map[string]string  "invalid_post_ids"
// @Failure      404   {object}  map[string]string  "post_not_found {post_id}"
// @Failure      409   {object}  map[string]string  "in_another_piece {post_id, piece_id}"
// @Failure      422   {object}  map[string]string  "same_post or different_campaign {post_id}"
// @Failure      503   {object}  map[string]string
// @Router       /api/posts/{id}/piece/link [post]
func (h *PostsHandler) LinkPiece(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	var req linkPieceRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	ids := slices.Compact(slices.Sorted(slices.Values(req.PostIDs)))
	if len(ids) == 0 || len(ids) > maxLinkPosts || slices.Contains(ids, "") {
		return rejectCode(c, fiber.StatusBadRequest, codeInvalidPostIDs, "post_ids must name 1 to 20 posts")
	}
	id := c.Params("id")
	if err := h.pieces.Link(reqCtx(c), id, req.PostIDs, cmp.Or(actorID(c), models.ActorSystem)); err != nil {
		return rejectPiece(c, err)
	}
	h.recordActivity(c, "post_piece_linked", activity.WithEntity("post", id),
		activity.WithPayload(map[string]any{"piece_id": h.pieceIDOf(c, id), "post_ids": ids}))
	return h.pieceOf(c, id)
}

// DetachPiece godoc
// @Summary      Unlink a post from its set
// @Description  Takes the post out of its set, keeping where it was copied from. When it was
// @Description  the original, the earliest remaining post (by date, undated last, then
// @Description  creation) becomes the original and every post is brought in step with it; a
// @Description  set left with one post dissolves.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/piece/detach [post]
func (h *PostsHandler) DetachPiece(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	id := c.Params("id")
	pieceID := h.pieceIDOf(c, id)
	if err := h.pieces.Detach(reqCtx(c), id, cmp.Or(actorID(c), models.ActorSystem)); err != nil {
		return rejectPiece(c, err)
	}
	h.recordActivity(c, "post_piece_detached", activity.WithEntity("post", id),
		activity.WithPayload(map[string]any{"piece_id": pieceID}))
	return c.JSON(fiber.Map{})
}

// MakeOriginal godoc
// @Summary      Make a post its set's original
// @Description  Makes the post the original of its set. Only the role changes, never a post's
// @Description  content; every other post is brought in step with the new original.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  models.PieceSummary
// @Failure      404  {object}  map[string]string  "post_not_found or not_in_piece"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/piece/original [post]
func (h *PostsHandler) MakeOriginal(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	id := c.Params("id")
	if err := h.pieces.MakeOriginal(reqCtx(c), id, cmp.Or(actorID(c), models.ActorSystem)); err != nil {
		return rejectPiece(c, err)
	}
	h.recordActivity(c, "post_piece_original_set", activity.WithEntity("post", id),
		activity.WithPayload(map[string]any{"piece_id": h.pieceIDOf(c, id)}))
	return h.pieceOf(c, id)
}

// pieceSuggestion is a post that looks like the same message.
type pieceSuggestion struct {
	Post    models.Post `json:"post"`
	Reasons []string    `json:"reasons" enums:"same_idea,same_title,similar_title,similar_opening"`
	// InOtherPiece: the post is an adaptation in another set and can't be
	// linked until it is unlinked there.
	InOtherPiece bool `json:"in_other_piece"`
}

type pieceSuggestionsResponse struct {
	Items []pieceSuggestion `json:"items"`
}

// PieceSuggestions godoc
// @Summary      Posts that look like the same message
// @Description  Up to 10 posts of the post's campaign, outside its set, that share an idea,
// @Description  the same or a similar title, or a similar opening: best first, those in no set
// @Description  before those in another, closest date first. Deterministic, no model call.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  pieceSuggestionsResponse
// @Failure      404  {object}  map[string]string  "post_not_found"
// @Failure      503  {object}  map[string]string
// @Router       /api/posts/{id}/piece/suggestions [get]
func (h *PostsHandler) PieceSuggestions(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	found, err := h.pieces.Suggestions(reqCtx(c), c.Params("id"))
	if err != nil {
		return rejectPiece(c, err)
	}
	ids := make([]string, len(found))
	for i, s := range found {
		ids[i] = s.PostID
	}
	posts, err := h.postsInOrder(c, ids)
	if err != nil {
		return err
	}
	items := make([]pieceSuggestion, 0, len(found))
	for _, s := range found {
		i := slices.IndexFunc(posts, func(p models.Post) bool { return p.ID == s.PostID })
		if i < 0 {
			continue // deleted since
		}
		items = append(items, pieceSuggestion{Post: posts[i], Reasons: s.Reasons, InOtherPiece: s.InOtherPiece})
	}
	return c.JSON(pieceSuggestionsResponse{Items: items})
}

type shiftPieceRequest struct {
	// Days moves the set's posts by this many days, -365 to 365, not 0.
	Days *int `json:"days"`
	// ExceptPostID leaves one member where it is.
	ExceptPostID string `json:"except_post_id"`
	// TZ is the IANA zone days are counted in; the campaign's by default.
	TZ string `json:"tz"`
}

// shiftSkipped is a post a shift left where it is.
type shiftSkipped struct {
	PostID string `json:"post_id"`
	Reason string `json:"reason" enums:"published,scheduled,unscheduled"`
}

type shiftPieceResponse struct {
	Moved   []string       `json:"moved"`
	Skipped []shiftSkipped `json:"skipped"`
}

// ShiftPiece godoc
// @Summary      Move a set's posts by N days
// @Description  Moves each post of the set by the same number of days, keeping its time of day
// @Description  in tz, exactly when a single post's date change would move it. Published and
// @Description  scheduled posts and posts with no date stay, and are listed in skipped. The
// @Description  moves share one transaction.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string             true  "Set id"
// @Param        body  body      shiftPieceRequest  true  "How far"
// @Success      200   {object}  shiftPieceResponse
// @Failure      400   {object}  map[string]string  "invalid_days or invalid_filter (tz)"
// @Failure      404   {object}  map[string]string  "piece_not_found"
// @Failure      422   {object}  map[string]string  "not_a_member (except_post_id)"
// @Failure      503   {object}  map[string]string
// @Router       /api/pieces/{id}/shift [post]
func (h *PostsHandler) ShiftPiece(c *fiber.Ctx) error {
	if h.pieces == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "sets are not available")
	}
	var req shiftPieceRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	if req.Days == nil || *req.Days == 0 || *req.Days < -maxShiftDays || *req.Days > maxShiftDays {
		return rejectCode(c, fiber.StatusBadRequest, codeInvalidDays, "days must be a whole number from -365 to 365, not 0")
	}
	in := piece.ShiftInput{PieceID: c.Params("id"), Days: *req.Days, ExceptPostID: req.ExceptPostID}
	if req.TZ != "" {
		loc, err := listquery.Location(url.Values{"tz": {req.TZ}})
		if err != nil {
			return listQueryFailure(c, err)
		}
		in.Location = loc
	}
	res, err := h.pieces.Shift(reqCtx(c), in, cmp.Or(actorID(c), models.ActorSystem))
	if err != nil {
		return rejectPiece(c, err)
	}
	out := shiftPieceResponse{Moved: res.Moved, Skipped: make([]shiftSkipped, len(res.Skipped))}
	for i, s := range res.Skipped {
		out.Skipped[i] = shiftSkipped(s)
	}
	h.recordActivity(c, "post_piece_shifted", activity.WithEntity("piece", in.PieceID),
		activity.WithPayload(map[string]any{"piece_id": in.PieceID, "days": in.Days, "moved": out.Moved, "skipped": out.Skipped}))
	return c.JSON(out)
}
