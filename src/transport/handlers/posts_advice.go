package handlers

import (
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
)

type adviceResponse struct {
	Advice []platforms.Advice `json:"advice"`
}

// Advice godoc
// @Summary      Non-blocking advice for a post
// @Description  Things worth fixing that never block publishing. For a
// @Description  Pinterest pin: an image that isn't 2:3, no destination link, an
// @Description  image without alt text, and other pins linking to the same page
// @Description  within 2 days. Other networks get an empty list.
// @Tags         posts
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Post Sqid"
// @Success      200  {object}  adviceResponse
// @Failure      404  {object}  map[string]string
// @Router       /api/posts/{id}/advice [get]
func (h *PostsHandler) Advice(c *fiber.Ctx) error {
	post, err := load(c, h.repo.GetByID, "post not found")
	if err != nil {
		return err
	}
	resp := adviceResponse{Advice: []platforms.Advice{}}
	if s := zernio.LookupSupportedBySqid(post.PlatformID); s == nil || s.ZernioID != pinterestboards.Platform {
		return c.JSON(resp)
	}
	atts, err := h.attachmentRepo.ListByPostID(reqCtx(c), post.ID)
	if err != nil {
		return err
	}
	repeated, err := h.repeatedLinks(c, post)
	if err != nil {
		return err
	}
	if advice := platforms.PinAdvice(post, atts, repeated); advice != nil {
		resp.Advice = advice
	}
	return c.JSON(resp)
}

// repeatedLinks counts the other posts on the post's platform linking to the
// same page within platforms.RepeatedLinkWindowDay days of the post's date
// (its schedule, or now when it has none).
func (h *PostsHandler) repeatedLinks(c *fiber.Ctx, post *models.Post) (int, error) {
	link := platforms.NormalizeLink(post.CTAUrl)
	if link == "" {
		return 0, nil
	}
	at := time.Now().UTC()
	if post.ScheduledAt != nil {
		at = *post.ScheduledAt
	}
	window := time.Duration(platforms.RepeatedLinkWindowDay) * 24 * time.Hour
	others, err := h.repo.ListLinkedInWindow(reqCtx(c), post.PlatformID, at.Add(-window), at.Add(window))
	if err != nil {
		return 0, err
	}
	n := 0
	for _, o := range others {
		if o.ID != post.ID && platforms.NormalizeLink(o.CTAUrl) == link {
			n++
		}
	}
	return n, nil
}
