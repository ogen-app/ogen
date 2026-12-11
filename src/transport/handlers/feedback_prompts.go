package handlers

import (
	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

// Feedback prompt and rating codes.
const (
	FeedbackCodePromptNotAvailable = "prompt_not_available"
	FeedbackCodeFeatureOff         = "feature_off"
)

const (
	activityPromptDismissed = "feedback_prompt_dismissed"
	activityAssistantRated  = "assistant_rated"
)

type feedbackPromptDTO struct {
	Key      string `json:"key"`
	Question string `json:"question"`
	Answer   string `json:"answer" enums:"faces,text"`
}

type feedbackPromptResponse struct {
	Prompt *feedbackPromptDTO `json:"prompt" extensions:"x-nullable"`
}

// NextPrompt godoc
// @Summary  The one-tap question to show the caller now
// @Description null when none is due. Each prompt is shown once, at most one a
// @Description day, and none after three dismissals in a row. Answer with
// @Description POST /api/feedback, source prompt and the prompt_key: a faces
// @Description prompt takes a rating (1–5) and an optional message, a text
// @Description prompt a message.
// @Tags     feedback
// @Produce  json
// @Security CookieAuth
// @Success  200 {object} handlers.feedbackPromptResponse
// @Router   /api/feedback/prompts [get]
func (h *FeedbackHandler) NextPrompt(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	p, err := h.svc.NextPrompt(reqCtx(c), caller)
	if err != nil {
		return err
	}
	resp := feedbackPromptResponse{}
	if p != nil {
		resp.Prompt = &feedbackPromptDTO{Key: p.Key, Question: p.Question, Answer: p.Answer}
	}
	return c.JSON(resp)
}

// PromptShown godoc
// @Summary  Record that a prompt was shown
// @Tags     feedback
// @Security CookieAuth
// @Param    key path string true "Prompt key"
// @Success  204
// @Failure  404 {object} map[string]string
// @Router   /api/feedback/prompts/{key}/shown [post]
func (h *FeedbackHandler) PromptShown(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	if err := h.svc.MarkPromptShown(reqCtx(c), caller, c.Params("key")); err != nil {
		return feedbackFailure(c, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// DismissPrompt godoc
// @Summary  Dismiss a prompt ("Not now")
// @Tags     feedback
// @Security CookieAuth
// @Param    key path string true "Prompt key"
// @Success  204
// @Failure  404 {object} map[string]string
// @Router   /api/feedback/prompts/{key}/dismiss [post]
func (h *FeedbackHandler) DismissPrompt(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	key := c.Params("key")
	if err := h.svc.DismissPrompt(reqCtx(c), caller, key); err != nil {
		return feedbackFailure(c, err)
	}
	if h.rec != nil {
		h.rec.Record(reqCtx(c), activity.CategoryFeedback, activityPromptDismissed,
			activity.WithSource(activity.SourceAPI), activity.WithTags(key))
	}
	return c.SendStatus(fiber.StatusNoContent)
}

type assistantRatingRequest struct {
	Value   models.AssistantRatingValue `json:"value" enums:"up,down"`
	Reasons []string                    `json:"reasons,omitempty"`
	Comment string                      `json:"comment,omitempty"`
}

type assistantRatingResponse struct {
	Value             models.AssistantRatingValue `json:"value"`
	FeedbackDisplayID string                      `json:"feedback_display_id,omitempty"`
}

// RateAnswer godoc
// @Summary  Rate an Assistant answer up or down
// @Description One rating per answer and user. A down vote with reasons
// @Description (made_up, off_brand, ignored_request, too_long, other) or a
// @Description comment sends a bug report linked to the answer, or updates it
// @Description while the Ogen team hasn't started on it; a later change of vote
// @Description keeps the report.
// @Tags     feedback
// @Accept   json
// @Produce  json
// @Security CookieAuth
// @Param    id   path string                           true "Assistant message id"
// @Param    body body handlers.assistantRatingRequest true "Rating"
// @Success  200 {object} handlers.assistantRatingResponse
// @Failure  404 {object} map[string]string "not an Assistant answer in the workspace, or code feature_off"
// @Failure  422 {object} handlers.feedbackRejection
// @Failure  429 {object} map[string]string "rate_limited, with Retry-After"
// @Router   /api/assistant/messages/{id}/rating [put]
func (h *FeedbackHandler) RateAnswer(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	var req assistantRatingRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	if ok, retry := h.ratings.allow(caller.UserID); !ok {
		setRetryAfter(c, retry)
		return rejectCode(c, fiber.StatusTooManyRequests, FeedbackCodeRateLimited, "too many ratings at once; try again later")
	}
	res, err := h.svc.RateAnswer(reqCtx(c), caller, c.Params("id"), feedback.RatingInput{
		Value: req.Value, Reasons: req.Reasons, Comment: req.Comment,
	})
	if err != nil {
		return feedbackFailure(c, err)
	}
	if h.rec != nil {
		h.rec.Record(reqCtx(c), activity.CategoryFeedback, activityAssistantRated,
			activity.WithEntity("assistant_message", c.Params("id")),
			activity.WithSource(activity.SourceAPI), activity.WithTags(string(res.Value)))
	}
	return c.JSON(assistantRatingResponse{Value: res.Value, FeedbackDisplayID: res.FeedbackDisplayID})
}

// ClearRating godoc
// @Summary  Remove the caller's rating of an Assistant answer
// @Description A report the rating sent stays.
// @Tags     feedback
// @Security CookieAuth
// @Param    id path string true "Assistant message id"
// @Success  204
// @Failure  404 {object} map[string]string
// @Router   /api/assistant/messages/{id}/rating [delete]
func (h *FeedbackHandler) ClearRating(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	if err := h.svc.ClearRating(reqCtx(c), caller, c.Params("id")); err != nil {
		return feedbackFailure(c, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}
