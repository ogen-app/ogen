package handlers

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"math"

	"github.com/gofiber/fiber/v2"
	_ "golang.org/x/image/webp" // registers WebP decoding for image.Decode

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// cropRequest is a crop rectangle in the source image's pixels.
type cropRequest struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width" validate:"required,gt=0"`
	Height int `json:"height" validate:"required,gt=0"`
}

// cropRatioTolerance is how far the rectangle may be from 2:3 (rounding).
const cropRatioTolerance = 0.01

// errBadRect: the rectangle leaves the image or isn't 2:3.
var errBadRect = errors.New("crop rectangle must lie inside the image and be 2:3")

// cropImage cuts r out of the encoded image raw and re-encodes it: JPEG at
// quality 90, PNG kept as PNG. An animated GIF can't be cropped to one frame
// without losing the animation, so it is refused.
func cropImage(raw []byte, r cropRequest) ([]byte, string, error) {
	if g, err := gif.DecodeAll(bytes.NewReader(raw)); err == nil && len(g.Image) > 1 {
		return nil, "", errors.New("animated GIFs can't be cropped")
	}
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, "", fmt.Errorf("decode image: %w", err)
	}
	rect := image.Rect(r.X, r.Y, r.X+r.Width, r.Y+r.Height).Add(src.Bounds().Min)
	if !rect.In(src.Bounds()) || math.Abs(float64(r.Width)/float64(r.Height)-2.0/3.0) > cropRatioTolerance {
		return nil, "", errBadRect
	}
	dst := image.NewRGBA(image.Rect(0, 0, r.Width, r.Height))
	draw.Draw(dst, dst.Bounds(), src, rect.Min, draw.Src)

	var out bytes.Buffer
	if format == "png" {
		err = png.Encode(&out, dst)
		return out.Bytes(), "image/png", err
	}
	err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 90})
	return out.Bytes(), "image/jpeg", err
}

// Crop godoc
// @Summary      Crop an image attachment
// @Description  Cuts a 2:3 rectangle (in source pixels) out of an image
// @Description  attachment and swaps the attachment for the cropped copy, in
// @Description  the same position and with the same alt text. The bank asset the
// @Description  image came from is untouched.
// @Tags         posts
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        post_id  path  string       true  "Post Sqid"
// @Param        id       path  string       true  "Attachment id"
// @Param        body     body  cropRequest  true  "Rectangle"
// @Success      200  {object}  attachmentResponse
// @Failure      404  {object}  map[string]string
// @Failure      409  {object}  map[string]string  "post is locked"
// @Failure      422  {object}  map[string]string  "not_an_image | bad_rect | animated_gif"
// @Router       /api/posts/{post_id}/attachments/{id}/crop [post]
func (h *PostAttachmentsHandler) Crop(c *fiber.Ctx) error {
	if h.storage == nil || h.image == nil {
		return rejectAttachment(c, fiber.StatusServiceUnavailable, models.UploadCodeServiceUnavailable, "image processing is not configured")
	}
	var req cropRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	post, err := loadParam(c, "post_id", h.postRepo.GetByID, "post not found")
	if err != nil {
		return err
	}
	if err := ensureMutable(post); err != nil {
		return err
	}
	old, err := h.repo.GetByID(reqCtx(c), c.Params("id"))
	if err != nil || old.PostID != post.ID {
		return fiber.NewError(fiber.StatusNotFound, "attachment not found")
	}
	if old.IsAnimated {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "animated_gif")
	}
	raw, err := h.readObject(c, old.S3Key)
	if err != nil {
		return err
	}
	cropped, mime, err := cropImage(raw, req)
	switch {
	case errors.Is(err, errBadRect):
		return fiber.NewError(fiber.StatusUnprocessableEntity, "bad_rect")
	case err != nil:
		return fiber.NewError(fiber.StatusUnprocessableEntity, "not_an_image")
	}

	session, err := sessionFrom(c)
	if err != nil {
		return err
	}
	id, err := models.NewID()
	if err != nil {
		return err
	}
	att := &models.PostAttachment{
		ID: id, PostID: post.ID, CreatedBy: session.UserID,
		AltText: old.AltText, AltTextEditedByUser: old.AltTextEditedByUser,
	}
	ext := map[string]string{"image/png": ".png"}[mime]
	if ext == "" {
		ext = ".jpg"
	}
	if err := h.storeImage(reqCtx(c), att, cropped, mime, ext, "cropped"+ext); err != nil {
		return attachmentError(c, err)
	}
	// Only growth counts against media_storage_bytes: the old copy goes.
	quota := quotaHold{}
	if grown := att.SizeBytes - old.SizeBytes; grown > 0 {
		quota, err = requireQuotaAmount(c, h.limiter, "media_storage_bytes", grown)
		if err != nil {
			h.dropObjects(c, att)
			return err
		}
	}
	if err := h.repo.Replace(reqCtx(c), old.ID, att); err != nil {
		h.dropObjects(c, att)
		if errors.Is(err, repository.ErrPostSubmitted) {
			return fiber.NewError(fiber.StatusConflict, errPostSubmittedAttachments)
		}
		return err
	}
	quota.dispatch(reqCtx(c))
	h.dropObjects(c, old)
	h.publishAttachmentsChanged(reqCtx(c), post.ID, att.ID, attachmentActionCreated, attachmentSourceEditor)
	h.hydrateURLs(reqCtx(c), att)
	return c.JSON(attachmentResponse{PostAttachment: att, PlatformValidation: nil})
}

// readObject reads a stored object whole.
func (h *PostAttachmentsHandler) readObject(c *fiber.Ctx, key string) ([]byte, error) {
	rc, err := h.storage.Download(reqCtx(c), key)
	if err != nil {
		return nil, fmt.Errorf("post_attachments: read %s: %w", key, err)
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(io.LimitReader(rc, maxImageUploadBytes()+1))
}

// dropObjects deletes an attachment's stored image and display copy. Best
// effort: a leftover object is only wasted space.
func (h *PostAttachmentsHandler) dropObjects(c *fiber.Ctx, att *models.PostAttachment) {
	for _, key := range []string{att.S3Key, att.ThumbnailS3Key} {
		if key == "" {
			continue
		}
		if err := h.storage.Delete(reqCtx(c), key); err != nil {
			slog.WarnContext(reqCtx(c), "post attachment object not deleted", logging.AttrComponent, "post_attachments",
				"key", key, logging.AttrError, err)
		}
	}
}
