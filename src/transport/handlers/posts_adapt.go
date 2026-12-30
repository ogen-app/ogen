package handlers

import (
	"cmp"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
)

// WithAdapt enables adapting a post to several platforms at once.
func (h *PostActionsHandler) WithAdapt(svc *adapt.Service) *PostActionsHandler {
	h.adaptSvc = svc
	return h
}

// adaptTarget is a platform, and optionally a post type and an account, to
// adapt the original for.
type adaptTarget struct {
	PlatformID string `json:"platform_id"`
	// PostType is the copy's type; empty picks it as Duplicate does.
	PostType        string `json:"post_type,omitempty"`
	SocialAccountID string `json:"social_account_id,omitempty"`
}

// adaptDraft is a proposed copy: what a create would make.
type adaptDraft struct {
	Target         adaptTarget           `json:"target"`
	Content        string                `json:"content"`
	ThreadSegments models.ThreadSegments `json:"thread_segments"`
	ScheduledAt    *time.Time            `json:"scheduled_at" extensions:"x-nullable"`
}

type adaptFailure struct {
	Target adaptTarget `json:"target"`
	Code   string      `json:"code" enums:"writer_failed,thread_too_long,usage_limit_exceeded,account_already_in_piece,timeout,source_changed,internal"`
	// Posts is, on thread_too_long only, how many posts the thread would
	// have, as clone's 422 says.
	Posts int `json:"posts,omitzero"`
	// MaxPosts is, on thread_too_long only, how many posts a thread may have.
	MaxPosts int `json:"max_posts,omitzero"`
}

type adaptRequest struct {
	// Targets are up to 8 platforms or accounts to adapt for.
	Targets []adaptTarget `json:"targets"`
	// Mode writes each copy for its platform (rewrite) or copies the text
	// as it is (copy).
	Mode string `json:"mode" enums:"rewrite,copy"`
	// Schedule dates the copies: one a day per platform after the original
	// (spread), the original's date (same_time), or none (unscheduled).
	Schedule string `json:"schedule" enums:"spread,same_time,unscheduled"`
	// DryRun proposes the drafts without creating anything.
	DryRun bool `json:"dry_run"`
	// Drafts creates exactly these, with no writer: targets, mode and
	// schedule are ignored.
	Drafts []adaptDraft `json:"drafts"`
}

type adaptResponse struct {
	// Posts are the drafts created (not on a dry run).
	Posts []*models.Post `json:"posts,omitempty"`
	// Drafts are the proposed drafts (dry run only).
	Drafts []adaptDraft   `json:"drafts,omitempty"`
	Failed []adaptFailure `json:"failed"`
}

func toAdaptTarget(t adapt.Target) adaptTarget { return adaptTarget(t) }

// AdaptPost godoc
// @Summary      Adapt a post to several platforms
// @Description  Makes the set's original into a draft for each target, written for its
// @Description  platform (rewrite) or copied as it is (copy), in the original's set and
// @Description  dated by schedule. Called on an adaptation, it adapts the original. Up to 8
// @Description  targets, 3 written at a time. A target that fails is listed in failed and
// @Description  the others go on; one whose account is already in the set is listed as
// @Description  account_already_in_piece. dry_run proposes the drafts and creates nothing;
// @Description  drafts creates exactly the given drafts with no writer. A create that would
// @Description  pass the plan's posts_total makes nothing and answers 402
// @Description  {"error":"entitlement_exceeded","feature":"posts_total","limit":N,"current":N}.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string        true  "Post Sqid"
// @Param        body  body      adaptRequest  true  "Targets and how"
// @Success      200   {object}  adaptResponse
// @Failure      402   {object}  map[string]interface{}  "usage_limit_exceeded, or entitlement_exceeded with feature, limit and current"
// @Failure      404   {object}  map[string]string  "post_not_found"
// @Failure      409   {object}  map[string]string  "no_targets"
// @Failure      422   {object}  map[string]interface{}  "too_many_targets, duplicate_target, account_already_in_piece, invalid_platform, invalid_post_type, account_unavailable, invalid_draft, invalid_mode or invalid_schedule; with target"
// @Failure      503   {object}  map[string]string
// @Router       /api/posts/{id}/adapt [post]
func (h *PostActionsHandler) AdaptPost(c *fiber.Ctx) error {
	if h.adaptSvc == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "adapting is not available")
	}
	var req adaptRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}
	in := adapt.Input{Mode: req.Mode, Schedule: req.Schedule, DryRun: req.DryRun, Actor: cmp.Or(actorID(c), models.ActorSystem)}
	for _, t := range req.Targets {
		in.Targets = append(in.Targets, adapt.Target(t))
	}
	for _, d := range req.Drafts {
		in.Drafts = append(in.Drafts, adapt.Draft{Target: adapt.Target(d.Target), Content: d.Content, ThreadSegments: d.ThreadSegments, ScheduledAt: d.ScheduledAt})
	}
	res, err := h.adaptSvc.Adapt(reqCtx(c), c.Params("id"), in)
	if err != nil {
		return rejectAdapt(c, err)
	}
	out := adaptResponse{Failed: make([]adaptFailure, len(res.Failed))}
	for i, f := range res.Failed {
		out.Failed[i] = adaptFailure{Target: toAdaptTarget(f.Target), Code: f.Code, Posts: f.Posts, MaxPosts: f.MaxPosts}
	}
	if req.DryRun {
		out.Drafts = make([]adaptDraft, len(res.Drafts))
		for i, d := range res.Drafts {
			out.Drafts[i] = adaptDraft{Target: toAdaptTarget(d.Target), Content: d.Content, ThreadSegments: d.ThreadSegments, ScheduledAt: d.ScheduledAt}
		}
		return c.JSON(out)
	}
	out.Posts = res.Posts
	h.avatars.decoratePosts(reqCtx(c), out.Posts...)
	mode := req.Mode
	if len(req.Drafts) > 0 {
		mode = "drafts"
	}
	h.recordActivity(c, "post_adapted", activity.WithEntity("post", c.Params("id")),
		activity.WithPayload(map[string]any{"source_post_id": c.Params("id"), "mode": mode, "created": len(res.Posts), "failed": len(res.Failed)}))
	return c.JSON(out)
}

// rejectAdapt answers adapt's refusals with their codes.
func rejectAdapt(c *fiber.Ctx, err error) error {
	if e, ok := errors.AsType[*adapt.Error](err); ok {
		status := fiber.StatusUnprocessableEntity
		if e.Code == adapt.CodeNoTargets {
			status = fiber.StatusConflict
		}
		var extra fiber.Map
		if e.Target != nil {
			extra = fiber.Map{"target": toAdaptTarget(*e.Target)}
		}
		return rejectCoded(c, status, e.Code, e.Msg, extra)
	}
	if limit, ok := errors.AsType[*usage.LimitExceededError](err); ok {
		return rejectCode(c, fiber.StatusPaymentRequired, "usage_limit_exceeded", limit.Error())
	}
	switch {
	case errors.Is(err, adapt.ErrPostNotFound):
		return rejectCode(c, fiber.StatusNotFound, codePostNotFound, "post not found")
	case errors.Is(err, adapt.ErrWriterUnavailable):
		return fiber.NewError(fiber.StatusServiceUnavailable, err.Error())
	}
	return err
}
