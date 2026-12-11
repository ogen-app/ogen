package handlers

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"expvar"
	"log/slog"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

// FeedbackCodeProcessingUnavailable is a finalize image-service couldn't
// process now; the client retries finalize.
const FeedbackCodeProcessingUnavailable = "processing_unavailable"

// savedDir holds, under an attachment's folder, the copies finalize saves.
const savedDir = "saved/"

const (
	feedbackPresignsPerHour = 30
	maxFeedbackNameRunes    = 100
)

var feedbackAttachmentBytes = expvar.NewInt("ogen_feedback_attachments_bytes_total")

type feedbackPresignRequest struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
}

// feedbackPresignResponse is where to PUT the file: send exactly Headers.
type feedbackPresignResponse struct {
	UploadID  string            `json:"upload_id"`
	URL       string            `json:"url"`
	Method    string            `json:"method" enums:"PUT"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expires_at"`
}

// PresignAttachment godoc
// @Summary  Presign an upload of a file to attach to feedback
// @Description Returns a PUT URL valid for 30 minutes. After the PUT, call
// @Description finalize with the upload_id. Up to 10 MB; PNG, JPEG, GIF, WebP,
// @Description MP4, QuickTime or PDF.
// @Tags     feedback
// @Accept   json
// @Produce  json
// @Security CookieAuth
// @Param    body body handlers.feedbackPresignRequest true "The file"
// @Success  201 {object} handlers.feedbackPresignResponse
// @Failure  422 {object} map[string]string "code: unsupported_media_type | too_large"
// @Failure  429 {object} map[string]string "rate_limited, with Retry-After"
// @Failure  503 {object} map[string]string
// @Router   /api/feedback/attachments/presign [post]
func (h *FeedbackHandler) PresignAttachment(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	if h.store == nil || h.pending == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "storage not configured")
	}
	var req feedbackPresignRequest
	if err := c.BodyParser(&req); err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid request body")
	}
	ct := strings.ToLower(strings.TrimSpace(req.ContentType))
	if _, ok := feedback.AttachmentKind(ct); !ok {
		return rejectCode(c, fiber.StatusUnprocessableEntity, models.UploadCodeUnsupportedMediaType,
			"attach a PNG, JPEG, GIF or WebP image, an MP4 or QuickTime video, or a PDF")
	}
	if req.Size <= 0 {
		return fiber.NewError(fiber.StatusBadRequest, "size is required and must be positive")
	}
	if req.Size > feedback.MaxFileBytes {
		return rejectCode(c, fiber.StatusUnprocessableEntity, models.UploadCodeTooLarge, "a file can be at most 10 MB")
	}
	if ok, retry := h.presigns.allow(caller.UserID); !ok {
		setRetryAfter(c, retry)
		return rejectCode(c, fiber.StatusTooManyRequests, FeedbackCodeRateLimited, "too many uploads at once; try again later")
	}
	ctx := reqCtx(c)
	id, err := models.NewID()
	if err != nil {
		return err
	}
	key := feedback.KeyPrefix(ctx, id) + feedbackFileName(req.Filename, ct)
	url, err := h.store.PresignedPutURL(ctx, key, ct, presignPutTTL)
	if err != nil {
		return err
	}
	expires := time.Now().Add(presignPutTTL)
	// The record goes in before the URL leaves, so an abandoned upload is
	// always swept.
	if err := h.pending.Create(ctx, &models.PendingUpload{
		ID: id, CreatedBy: new(caller.UserID), ContentType: ct, S3Key: key, SizeBytes: req.Size, ExpiresAt: expires,
	}); err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(feedbackPresignResponse{
		UploadID:  id,
		URL:       url,
		Method:    fiber.MethodPut,
		Headers:   map[string]string{fiber.HeaderContentType: ct},
		ExpiresAt: expires.UTC(),
	})
}

type feedbackFinalizeRequest struct {
	UploadID string `json:"upload_id"`
}

type feedbackFinalizedResponse struct {
	AttachmentID string                        `json:"attachment_id"`
	Kind         models.FeedbackAttachmentKind `json:"kind"`
	Name         string                        `json:"name"`
	Size         int64                         `json:"size"`
	PreviewURL   *string                       `json:"preview_url,omitempty"`
}

// FinalizeAttachment godoc
// @Summary  Finalize a feedback upload
// @Description Saves a copy of the upload the PUT URL can no longer change and
// @Description deletes the upload: an image without its metadata (location,
// @Description camera), any other file as uploaded, checked against 10 MB.
// @Description The attachment is the caller's until feedback is sent
// @Description with its id; one never sent is deleted after a day. Repeating a
// @Description finalize that succeeded returns the same attachment.
// @Tags     feedback
// @Accept   json
// @Produce  json
// @Security CookieAuth
// @Param    body body handlers.feedbackFinalizeRequest true "The upload"
// @Success  201 {object} handlers.feedbackFinalizedResponse
// @Failure  404 {object} map[string]string "unknown or another user's upload_id"
// @Failure  422 {object} map[string]string "code: upload_expired | too_large | empty_file | invalid_file | unsupported_media_type"
// @Failure  503 {object} map[string]string "code: processing_unavailable; retry finalize"
// @Router   /api/feedback/attachments/finalize [post]
func (h *FeedbackHandler) FinalizeAttachment(c *fiber.Ctx) error {
	caller, err := feedbackCaller(c)
	if err != nil {
		return err
	}
	if h.store == nil || h.repo == nil {
		return fiber.NewError(fiber.StatusServiceUnavailable, "storage not configured")
	}
	var req feedbackFinalizeRequest
	if err := c.BodyParser(&req); err != nil || req.UploadID == "" {
		return fiber.NewError(fiber.StatusBadRequest, "upload_id is required")
	}
	ctx := reqCtx(c)
	done, err := h.finalizedAttachment(ctx, req.UploadID, caller.AccountID)
	if err != nil {
		return err
	}
	if done != nil {
		return h.respondFinalized(c, done)
	}
	pu, err := h.repo.PendingUpload(ctx, req.UploadID, caller.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return fiber.NewError(fiber.StatusNotFound, "upload not found")
	}
	if err != nil {
		return err
	}
	att, fresh, err := h.savedCopy(ctx, pu, caller.AccountID)
	if err != nil {
		return feedbackUploadFailure(c, err)
	}
	if fresh {
		// The copy is recorded before the upload goes: a retry resumes from
		// it, and if none comes the sweep deletes the upload's whole folder.
		if err := h.repo.RecordSavedCopy(ctx, pu.ID, att.S3Key, att.MimeType); err != nil {
			h.deleteObject(ctx, att.S3Key)
			return h.lostFinalize(c, pu.ID, caller.AccountID, err)
		}
	}
	// The upload goes before its pending record does, so an image's original
	// never outlives a finalize unrecorded. A failure leaves both recorded
	// for the retry or the sweep.
	if err := h.store.Delete(ctx, feedback.KeyPrefix(ctx, pu.ID)+att.Name); err != nil {
		return rejectCode(c, fiber.StatusServiceUnavailable, FeedbackCodeProcessingUnavailable, "the upload couldn't be finalized; retry finalize")
	}
	if err := h.repo.FinalizeAttachment(ctx, pu.ID, att); err != nil {
		if !errors.Is(err, repository.ErrPendingUploadGone) {
			// The copy stays recorded: a retry finishes without a new upload.
			return err
		}
		// A concurrent finalize won. Delete this attempt's copy unless the
		// winner saved that same copy.
		if fresh {
			if done, ferr := h.finalizedAttachment(ctx, pu.ID, caller.AccountID); ferr != nil || done == nil || done.S3Key != att.S3Key {
				h.deleteObject(ctx, att.S3Key)
			}
		}
		return h.lostFinalize(c, pu.ID, caller.AccountID, err)
	}
	feedbackAttachmentBytes.Add(att.SizeBytes)
	return h.respondFinalized(c, att)
}

// lostFinalize answers a finalize whose pending record went meanwhile: the
// attachment a concurrent finalize saved, or upload_expired when the sweep
// took it. Any other err is returned as is.
func (h *FeedbackHandler) lostFinalize(c *fiber.Ctx, uploadID, accountID string, err error) error {
	if !errors.Is(err, repository.ErrPendingUploadGone) {
		return err
	}
	done, err := h.finalizedAttachment(reqCtx(c), uploadID, accountID)
	if err != nil {
		return err
	}
	if done == nil {
		return rejectCode(c, fiber.StatusUnprocessableEntity, models.UploadCodeUploadExpired, "the upload expired; attach the file again")
	}
	return h.respondFinalized(c, done)
}

// savedCopy is the attachment to save for pu: the copy an earlier attempt
// recorded, or a fresh one (fresh true) prepared now.
func (h *FeedbackHandler) savedCopy(ctx context.Context, pu *models.PendingUpload, accountID string) (*models.FeedbackAttachment, bool, error) {
	if !strings.HasPrefix(pu.S3Key, feedback.KeyPrefix(ctx, pu.ID)+savedDir) {
		att, err := h.prepareAttachment(ctx, pu, accountID)
		return att, true, err
	}
	kind, ok := feedback.AttachmentKind(pu.ContentType)
	if !ok {
		return nil, false, rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeUnsupportedMediaType, "file type is not accepted")
	}
	info, err := h.store.Head(ctx, pu.S3Key)
	if err != nil {
		return nil, false, rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeUploadExpired, "the upload expired; attach the file again")
	}
	return &models.FeedbackAttachment{
		ID: pu.ID, AccountID: accountID, Kind: kind, Name: path.Base(pu.S3Key),
		MimeType: pu.ContentType, SizeBytes: info.Size, S3Key: pu.S3Key,
	}, false, nil
}

// finalizedAttachment is the account's attachment from an upload finalized
// earlier, nil when there is none.
func (h *FeedbackHandler) finalizedAttachment(ctx context.Context, uploadID, accountID string) (*models.FeedbackAttachment, error) {
	a, err := h.repo.Attachment(ctx, uploadID, accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// prepareAttachment checks the upload and saves this attempt's own copy at a
// key the caller's PUT URL can't reach: an image without its metadata, any
// other file as uploaded. The copy's size is the one recorded and checked,
// so a file replaced through the PUT URL meanwhile can't slip past the cap.
// A refused upload is deleted; its pending record stays for the sweep.
// Refusals come back as *attachmentReject.
func (h *FeedbackHandler) prepareAttachment(ctx context.Context, pu *models.PendingUpload, accountID string) (*models.FeedbackAttachment, error) {
	kind, ok := feedback.AttachmentKind(pu.ContentType)
	if !ok {
		return nil, rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeUnsupportedMediaType, "file type is not accepted")
	}
	info, err := h.store.Head(ctx, pu.S3Key)
	if err != nil {
		return nil, rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeUploadExpired, "the file wasn't uploaded, or the upload expired; attach it again")
	}
	if err := h.checkSize(ctx, info.Size, pu.S3Key); err != nil {
		return nil, err
	}
	attempt, err := models.NewID()
	if err != nil {
		return nil, err
	}
	name := path.Base(pu.S3Key)
	saved := feedback.KeyPrefix(ctx, pu.ID) + savedDir + attempt + "/" + name
	att := &models.FeedbackAttachment{
		ID: pu.ID, AccountID: accountID, Kind: kind, Name: name, MimeType: pu.ContentType, S3Key: saved,
	}
	if kind == models.FeedbackAttachmentImage {
		if h.image == nil {
			return nil, rejectUpload(fiber.StatusServiceUnavailable, models.UploadCodeServiceUnavailable, "image processing is unavailable")
		}
		prep, err := stripImageMetadata(ctx, h.store, h.image, pu.S3Key, saved, pu.ContentType, name)
		if err != nil {
			if r, ok := errors.AsType[*attachmentReject](err); !ok || r.code != models.UploadCodeServiceUnavailable {
				h.deleteObject(ctx, pu.S3Key)
			}
			return nil, err
		}
		att.MimeType, att.SizeBytes = cmp.Or(prep.Mime, pu.ContentType), prep.SizeBytes
	} else {
		if err := h.store.Copy(ctx, pu.S3Key, saved); err != nil {
			return nil, err
		}
		copied, err := h.store.Head(ctx, saved)
		if err != nil {
			h.deleteObject(ctx, saved)
			return nil, err
		}
		att.SizeBytes = copied.Size
	}
	if err := h.checkSize(ctx, att.SizeBytes, pu.S3Key); err != nil {
		h.deleteObject(ctx, saved)
		return nil, err
	}
	return att, nil
}

// checkSize refuses an empty file or one over the cap, deleting the upload.
func (h *FeedbackHandler) checkSize(ctx context.Context, size int64, uploadKey string) error {
	switch {
	case size == 0:
		h.deleteObject(ctx, uploadKey)
		return rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeEmptyFile, "the file is empty")
	case size > feedback.MaxFileBytes:
		h.deleteObject(ctx, uploadKey)
		return rejectUpload(fiber.StatusUnprocessableEntity, models.UploadCodeTooLarge, "a file can be at most 10 MB")
	}
	return nil
}

// feedbackUploadFailure renders an upload refusal. image-service being
// unavailable is a 503 the client retries; every other refusal is a 422.
func feedbackUploadFailure(c *fiber.Ctx, err error) error {
	r, ok := errors.AsType[*attachmentReject](err)
	if !ok {
		return err
	}
	if r.code == models.UploadCodeServiceUnavailable {
		return rejectCode(c, fiber.StatusServiceUnavailable, FeedbackCodeProcessingUnavailable, "image processing is temporarily unavailable; retry finalize")
	}
	return rejectCode(c, fiber.StatusUnprocessableEntity, r.code, r.msg)
}

func (h *FeedbackHandler) respondFinalized(c *fiber.Ctx, a *models.FeedbackAttachment) error {
	resp := feedbackFinalizedResponse{AttachmentID: a.ID, Kind: a.Kind, Name: a.Name, Size: a.SizeBytes}
	if a.Kind == models.FeedbackAttachmentImage {
		resp.PreviewURL = objectURL(reqCtx(c), h.store, h.publicRead, a.S3Key)
	}
	return c.Status(fiber.StatusCreated).JSON(resp)
}

func (h *FeedbackHandler) deleteObject(ctx context.Context, key string) {
	if err := h.store.Delete(ctx, key); err != nil {
		slog.WarnContext(ctx, "feedback upload not deleted", logging.AttrComponent, "feedback_attachments",
			"key", key, logging.AttrError, err)
	}
}

// feedbackFileName makes a filename safe for a storage key: letters, digits,
// dot, dash and underscore, others turned to dashes, at most 100 runes. An
// empty name becomes "file" with the content type's extension.
func feedbackFileName(name, contentType string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), `\`, "/"))
	var b strings.Builder
	dash := false
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
			dash = false
		} else if !dash {
			b.WriteRune('-')
			dash = true
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		out = "file" + feedbackExt(contentType)
	}
	if r := []rune(out); len(r) > maxFeedbackNameRunes {
		out = string(r[len(r)-maxFeedbackNameRunes:])
	}
	return out
}

func feedbackExt(contentType string) string {
	switch contentType {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "application/pdf":
		return ".pdf"
	default:
		return ""
	}
}
