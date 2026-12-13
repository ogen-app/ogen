package handlers

import (
	"cmp"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

// Feedback rejection codes.
const (
	FeedbackCodeInvalid           = "invalid_feedback"
	FeedbackCodeAttachmentInvalid = "attachment_invalid"
	FeedbackCodeContextTooLarge   = "context_too_large"
	FeedbackCodeRateLimited       = "rate_limited"
)

// Activity types of feedback.
const activityFeedbackSent = "feedback_sent"

const (
	feedbackCreatesPerHour = 10
	feedbackRatingsPerHour = 60
	feedbackPageDefault    = 20
	feedbackPageMax        = 100
)

// FeedbackHandler serves the feedback a user sends from inside Ogen and their
// "Your feedback" list. The Ogen team triages it from Harbor over gRPC.
type FeedbackHandler struct {
	svc        *feedback.Service
	store      storage.Storage
	publicRead bool
	rec        *activity.Recorder
	auth       fiber.Handler
	creates    *keyedRateLimiter
	presigns   *keyedRateLimiter
	ratings    *keyedRateLimiter

	// repo, pending and image back attachment uploads; without repo and
	// pending, uploads answer 503, and without image, images do.
	repo    repository.FeedbackRepository
	pending repository.PendingUploadRepository
	image   ImagePreparer
}

// NewFeedbackHandler wires the feedback endpoints. A nil recorder records
// nothing.
func NewFeedbackHandler(svc *feedback.Service, store storage.Storage, publicRead bool, rec *activity.Recorder, auth fiber.Handler) *FeedbackHandler {
	return &FeedbackHandler{
		svc: svc, store: store, publicRead: publicRead, rec: rec, auth: auth,
		creates:  newKeyedRateLimiter(feedbackCreatesPerHour, time.Hour),
		presigns: newKeyedRateLimiter(feedbackPresignsPerHour, time.Hour),
		ratings:  newKeyedRateLimiter(feedbackRatingsPerHour, time.Hour),
	}
}

// WithAttachments enables attachment uploads.
func (h *FeedbackHandler) WithAttachments(repo repository.FeedbackRepository, pending repository.PendingUploadRepository, image ImagePreparer) *FeedbackHandler {
	h.repo, h.pending, h.image = repo, pending, image
	return h
}

func (h *FeedbackHandler) Register(app *fiber.App) {
	g := app.Group("/api/feedback", h.auth)
	g.Get("/config", h.Config)
	g.Post("/attachments/presign", h.PresignAttachment)
	g.Post("/attachments/finalize", h.FinalizeAttachment)
	g.Get("/prompts", h.NextPrompt)
	g.Post("/prompts/:key/shown", h.PromptShown)
	g.Post("/prompts/:key/dismiss", h.DismissPrompt)
	app.Put("/api/assistant/messages/:id/rating", h.auth, h.RateAnswer)
	app.Delete("/api/assistant/messages/:id/rating", h.auth, h.ClearRating)
	g.Get("/", h.List)
	g.Post("/", h.Create)
	g.Get("/:id", h.Get)
}

func feedbackCaller(c *fiber.Ctx) (feedback.Caller, error) {
	s, err := sessionFrom(c)
	if err != nil {
		return feedback.Caller{}, err
	}
	return feedback.Caller{
		TenantID:  s.TenantID,
		AccountID: s.AccountID,
		UserID:    s.UserID,
		UserAgent: c.Get(fiber.HeaderUserAgent),
	}, nil
}

// feedbackFailure renders a use-case refusal as its coded response.
func feedbackFailure(c *fiber.Ctx, err error) error {
	if ve, ok := errors.AsType[*feedback.ValidationError](err); ok {
		return c.Status(fiber.StatusUnprocessableEntity).JSON(feedbackRejection{
			Code: FeedbackCodeInvalid, Error: ve.Error(), Field: ve.Field,
		})
	}
	switch {
	case errors.Is(err, feedback.ErrAttachmentInvalid):
		return rejectCode(c, fiber.StatusUnprocessableEntity, FeedbackCodeAttachmentInvalid, err.Error())
	case errors.Is(err, feedback.ErrContextTooLarge):
		return rejectCode(c, fiber.StatusUnprocessableEntity, FeedbackCodeContextTooLarge, err.Error())
	case errors.Is(err, feedback.ErrNotFound), errors.Is(err, feedback.ErrUnknownPrompt):
		return fiber.NewError(fiber.StatusNotFound, err.Error())
	case errors.Is(err, feedback.ErrPromptNotAvailable):
		return rejectCode(c, fiber.StatusConflict, FeedbackCodePromptNotAvailable, err.Error())
	case errors.Is(err, feedback.ErrFeatureOff):
		return rejectCode(c, fiber.StatusNotFound, FeedbackCodeFeatureOff, err.Error())
	}
	return err
}

// feedbackConfigResponse is what the form needs before it opens.
type feedbackConfigResponse struct {
	MaxFiles        int      `json:"max_files"`
	MaxFileBytes    int64    `json:"max_file_bytes"`
	AcceptedTypes   []string `json:"accepted_types"`
	AssistantThumbs bool     `json:"assistant_thumbs"`
	Prompts         bool     `json:"prompts"`
}

// Config godoc
// @Summary  Limits and switches of the feedback form
// @Tags     feedback
// @Produce  json
// @Security CookieAuth
// @Success  200 {object} handlers.feedbackConfigResponse
// @Router   /api/feedback/config [get]
func (h *FeedbackHandler) Config(c *fiber.Ctx) error {
	st, err := h.svc.Settings(reqCtx(c))
	if err != nil {
		return err
	}
	prompts := false
	for _, on := range st.Prompts {
		prompts = prompts || on
	}
	return c.JSON(feedbackConfigResponse{
		MaxFiles:        feedback.MaxAttachments,
		MaxFileBytes:    feedback.MaxFileBytes,
		AcceptedTypes:   feedback.AcceptedTypes(),
		AssistantThumbs: st.AssistantThumbs,
		Prompts:         prompts,
	})
}

// feedbackCreateRequest is a piece of feedback as the form sends it.
type feedbackCreateRequest struct {
	Type          models.FeedbackType    `json:"type" enums:"bug,idea,question,praise"`
	Message       string                 `json:"message"`
	Details       map[string]any         `json:"details,omitempty"`
	Rating        *int                   `json:"rating,omitempty"`
	AttachmentIDs []string               `json:"attachment_ids,omitempty"`
	Context       feedback.ClientContext `json:"context"`
	Source        models.FeedbackSource  `json:"source,omitempty" enums:"form,prompt"`
	// PromptKey is the prompt a source prompt answers.
	PromptKey string `json:"prompt_key,omitempty"`
}

// feedbackCreatedResponse is what the toast shows.
type feedbackCreatedResponse struct {
	ID          string                `json:"id"`
	Number      int64                 `json:"number"`
	DisplayID   string                `json:"display_id"`
	Status      models.FeedbackStatus `json:"status"`
	StatusLabel string                `json:"status_label"`
}

// feedbackRejection is a 422 or 429 with a stable code. Field names the
// refused field of an invalid_feedback.
type feedbackRejection struct {
	Code  string `json:"code" enums:"invalid_feedback,attachment_invalid,context_too_large"`
	Error string `json:"error"`
	Field string `json:"field,omitempty"`
}

// Create godoc
// @Summary  Send feedback
// @Description Stores a bug, idea, question or praise with the context the
// @Description form showed. The server stamps the API version, user agent,
// @Description workspace, user and time, and drops a campaign or post id that
// @Description isn't the workspace's. A rating is accepted on praise only.
// @Tags     feedback
// @Accept   json
// @Produce  json
// @Security CookieAuth
// @Param    body body handlers.feedbackCreateRequest true "Feedback"
// @Success  201 {object} handlers.feedbackCreatedResponse
// @Failure  422 {object} handlers.feedbackRejection
// @Failure  429 {object} map[string]string "rate_limited, with Retry-After"
// @Router   /api/feedback [post]
func (h *FeedbackHandler) Create(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	var req feedbackCreateRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	source := cmp.Or(req.Source, models.FeedbackSourceForm)
	if source != models.FeedbackSourceForm && source != models.FeedbackSourcePrompt {
		return feedbackFailure(c, &feedback.ValidationError{Field: "source", Msg: "must be form or prompt"})
	}
	if (source == models.FeedbackSourcePrompt) != (req.PromptKey != "") {
		return feedbackFailure(c, &feedback.ValidationError{Field: "prompt_key", Msg: "goes with source prompt, and only with it"})
	}
	if ok, retry := h.creates.allow(caller.UserID); !ok {
		setRetryAfter(c, retry)
		return rejectCode(c, fiber.StatusTooManyRequests, FeedbackCodeRateLimited, "too much feedback at once; try again later")
	}
	f, err := h.svc.Create(reqCtx(c), caller, feedback.Input{
		Type:          req.Type,
		Source:        source,
		PromptKey:     req.PromptKey,
		Message:       req.Message,
		Details:       req.Details,
		Rating:        req.Rating,
		AttachmentIDs: req.AttachmentIDs,
		Context:       req.Context,
	})
	if err != nil {
		return feedbackFailure(c, err)
	}
	if h.rec != nil {
		h.rec.Record(reqCtx(c), activity.CategoryFeedback, activityFeedbackSent,
			activity.WithEntity("feedback", f.ID),
			activity.WithSource(activity.SourceAPI),
			activity.WithTags(string(f.Type), string(f.Source)))
	}
	return c.Status(fiber.StatusCreated).JSON(feedbackCreatedResponse{
		ID:          f.ID,
		Number:      f.Number,
		DisplayID:   f.DisplayID(),
		Status:      f.Status,
		StatusLabel: feedback.StatusLabel(f.Status, f.Type),
	})
}

// feedbackSummaryDTO is a row of "Your feedback".
type feedbackSummaryDTO struct {
	ID          string                `json:"id"`
	DisplayID   string                `json:"display_id"`
	Type        models.FeedbackType   `json:"type"`
	Title       string                `json:"title"`
	Status      models.FeedbackStatus `json:"status"`
	StatusLabel string                `json:"status_label"`
	ReplyCount  int                   `json:"reply_count"`
	Unread      bool                  `json:"unread"`
	CreatedAt   time.Time             `json:"created_at"`
	UpdatedAt   time.Time             `json:"updated_at"`
}

// feedbackCountsDTO counts all the caller's items in the workspace, whatever
// the state filter: the filter chips' numbers and the menu's unread badge.
type feedbackCountsDTO struct {
	All    int `json:"all"`
	Open   int `json:"open"`
	Closed int `json:"closed"`
	Unread int `json:"unread"`
}

type feedbackListResponse struct {
	Items  []feedbackSummaryDTO `json:"items"`
	Counts feedbackCountsDTO    `json:"counts"`
	// NextCursor continues the list; null on the last page.
	NextCursor *string `json:"next_cursor" extensions:"x-nullable"`
}

// List godoc
// @Summary  List the caller's feedback in the active workspace
// @Description Newest activity first. state=open is new, in review, accepted
// @Description and in progress; closed is everything else. counts cover all
// @Description the caller's items in the workspace, whatever the filter.
// @Tags     feedback
// @Produce  json
// @Security CookieAuth
// @Param    state  query string false "open, closed or all (default)"
// @Param    limit  query int    false "Page size, 1 to 100 (default 20)"
// @Param    cursor query string false "next_cursor of the previous page"
// @Success  200 {object} handlers.feedbackListResponse
// @Failure  400 {object} map[string]string "code: invalid_filter | invalid_cursor"
// @Router   /api/feedback [get]
func (h *FeedbackHandler) List(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	f, err := feedbackListFilter(c)
	if fe, ok := errors.AsType[*feedbackFilterError](err); ok {
		return rejectCode(c, fiber.StatusBadRequest, fe.code, fe.msg)
	}
	if err != nil {
		return err
	}
	page, err := h.svc.List(reqCtx(c), caller, f)
	if err != nil {
		return err
	}
	resp := feedbackListResponse{
		Items: make([]feedbackSummaryDTO, 0, len(page.Items)),
		Counts: feedbackCountsDTO{
			All:    page.Counts.All,
			Open:   page.Counts.Open,
			Closed: page.Counts.All - page.Counts.Open,
			Unread: page.Counts.Unread,
		},
	}
	for _, s := range page.Items {
		resp.Items = append(resp.Items, feedbackSummaryDTO{
			ID:          s.Feedback.ID,
			DisplayID:   s.Feedback.DisplayID(),
			Type:        s.Feedback.Type,
			Title:       s.Title,
			Status:      s.Feedback.Status,
			StatusLabel: s.StatusLabel,
			ReplyCount:  s.ReplyCount,
			Unread:      s.Unread,
			CreatedAt:   s.Feedback.CreatedAt,
			UpdatedAt:   s.Feedback.ActivityAt,
		})
	}
	if page.NextID != "" {
		resp.NextCursor = new(encodeFeedbackCursor(page.NextActivity, page.NextID))
	}
	return c.JSON(resp)
}

// feedbackFilterError is a list query the API refuses, with its code.
type feedbackFilterError struct{ code, msg string }

func (e *feedbackFilterError) Error() string { return e.msg }

func feedbackListFilter(c *fiber.Ctx) (repository.FeedbackListFilter, error) {
	f := repository.FeedbackListFilter{Limit: feedbackPageDefault}
	switch state := repository.FeedbackState(c.Query("state")); state {
	case "", repository.FeedbackStateAll:
		f.State = repository.FeedbackStateAll
	case repository.FeedbackStateOpen, repository.FeedbackStateClosed:
		f.State = state
	default:
		return f, &feedbackFilterError{"invalid_filter", "state must be open, closed or all"}
	}
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > feedbackPageMax {
			return f, &feedbackFilterError{"invalid_filter", "limit must be 1 to 100"}
		}
		f.Limit = n
	}
	if raw := c.Query("cursor"); raw != "" {
		at, id, ok := decodeFeedbackCursor(raw)
		if !ok {
			return f, &feedbackFilterError{"invalid_cursor", "cursor is not valid"}
		}
		f.CursorActivity, f.CursorID = at, id
	}
	return f, nil
}

// encodeFeedbackCursor is base64url("<unix nanos>|<id>").
func encodeFeedbackCursor(at time.Time, id string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(at.UnixNano(), 10) + "|" + id))
}

func decodeFeedbackCursor(raw string) (time.Time, string, bool) {
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return time.Time{}, "", false
	}
	nanos, id, ok := strings.Cut(string(b), "|")
	if !ok || id == "" {
		return time.Time{}, "", false
	}
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}, "", false
	}
	return time.Unix(0, n).UTC(), id, true
}

type feedbackAttachmentDTO struct {
	ID     string                        `json:"id"`
	Kind   models.FeedbackAttachmentKind `json:"kind"`
	Name   string                        `json:"name"`
	Size   int64                         `json:"size"`
	URL    *string                       `json:"url" extensions:"x-nullable"`
	Purged bool                          `json:"purged"`
}

// feedbackTimelineEntryDTO is a reply (kind message: body, author_label) or a
// status change (kind status: from_label, to_label, reason_label).
type feedbackTimelineEntryDTO struct {
	Kind        string    `json:"kind" enums:"message,status"`
	Body        string    `json:"body,omitempty"`
	AuthorLabel string    `json:"author_label,omitempty"`
	FromLabel   string    `json:"from_label,omitempty"`
	ToLabel     string    `json:"to_label,omitempty"`
	ReasonLabel string    `json:"reason_label,omitempty"`
	At          time.Time `json:"at"`
}

type feedbackMergedIntoDTO struct {
	DisplayID string `json:"display_id"`
}

type feedbackDetailResponse struct {
	ID          string                     `json:"id"`
	DisplayID   string                     `json:"display_id"`
	Type        models.FeedbackType        `json:"type"`
	Message     string                     `json:"message"`
	Details     models.JSONMap             `json:"details"`
	Rating      *int                       `json:"rating" extensions:"x-nullable"`
	Status      models.FeedbackStatus      `json:"status"`
	StatusLabel string                     `json:"status_label"`
	Attachments []feedbackAttachmentDTO    `json:"attachments"`
	Timeline    []feedbackTimelineEntryDTO `json:"timeline"`
	MergedInto  *feedbackMergedIntoDTO     `json:"merged_into,omitempty"`
	CreatedAt   time.Time                  `json:"created_at"`
}

// Get godoc
// @Summary  Read one of the caller's feedback items
// @Description The public timeline only: the Ogen team's replies and status
// @Description changes, never internal notes. A merged item shows the status
// @Description and timeline of the item it was merged into. Marks the item seen.
// @Tags     feedback
// @Produce  json
// @Security CookieAuth
// @Param    id path string true "Feedback id"
// @Success  200 {object} handlers.feedbackDetailResponse
// @Failure  404 {object} map[string]string
// @Router   /api/feedback/{id} [get]
func (h *FeedbackHandler) Get(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	ctx := reqCtx(c)
	d, err := h.svc.Get(ctx, caller, c.Params("id"))
	if err != nil {
		return feedbackFailure(c, err)
	}
	f := d.Feedback
	resp := feedbackDetailResponse{
		ID:          f.ID,
		DisplayID:   f.DisplayID(),
		Type:        f.Type,
		Message:     f.Message,
		Details:     f.Details,
		Rating:      f.Rating,
		Status:      d.Status,
		StatusLabel: d.StatusLabel,
		Attachments: make([]feedbackAttachmentDTO, 0, len(d.Attachments)),
		Timeline:    make([]feedbackTimelineEntryDTO, 0, len(d.Timeline)),
		CreatedAt:   f.CreatedAt,
	}
	for _, a := range d.Attachments {
		dto := feedbackAttachmentDTO{ID: a.ID, Kind: a.Kind, Name: a.Name, Size: a.SizeBytes, Purged: a.PurgedAt != nil}
		if !dto.Purged {
			dto.URL = objectURL(ctx, h.store, h.publicRead, a.S3Key)
		}
		resp.Attachments = append(resp.Attachments, dto)
	}
	for _, e := range d.Timeline {
		resp.Timeline = append(resp.Timeline, feedbackTimelineEntryDTO(e))
	}
	if d.MergedInto != "" {
		resp.MergedInto = &feedbackMergedIntoDTO{DisplayID: d.MergedInto}
	}
	return c.JSON(resp)
}
