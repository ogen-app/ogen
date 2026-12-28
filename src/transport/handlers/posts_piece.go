package handlers

import (
	"errors"
	"slices"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/piece"
)

// WithPieces enables reading a post's set: the original and its adaptations.
func (h *PostsHandler) WithPieces(svc *piece.Service) *PostsHandler {
	h.pieces = svc
	return h
}

func (h *PostsHandler) registerPieces(g fiber.Router) {
	g.Get("/:id/piece", h.auth, h.GetPiece)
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
	switch {
	case errors.Is(err, piece.ErrPostNotFound):
		return rejectCode(c, fiber.StatusNotFound, "post_not_found", "post not found")
	case errors.Is(err, piece.ErrNotInPiece):
		return rejectCode(c, fiber.StatusNotFound, "not_in_piece", "the post is not in a set")
	case err != nil:
		return err
	}
	posts, err := h.repo.Query(reqCtx(c), models.PostQuery{IDs: ids})
	if err != nil {
		return err
	}
	slices.SortFunc(posts, func(a, b models.Post) int {
		return slices.Index(ids, a.ID) - slices.Index(ids, b.ID)
	})
	h.decorateCovers(c, posts)
	now := time.Now().UTC()
	for i := range posts {
		decorateTelegram(&posts[i], now)
	}
	return c.JSON(pieceResponse{
		Piece: pieceRef{ID: pc.ID, CampaignID: pc.CampaignID, OriginalPostID: pc.OriginalPostID, CreatedAt: pc.CreatedAt},
		Posts: posts,
	})
}
