package marketing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // GIF decoding for image.DecodeConfig
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/image/draw"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// Email images: up to 5 MB uploaded, scaled down to at most twice the
// email's 600 px column.
const (
	maxImageBytes = 5 << 20
	maxImageWidth = 1200
	// The decoded size an upload may have: a 40-megapixel image decodes to
	// 160 MB of RGBA.
	maxImageSide   = 10_000
	maxImagePixels = 40_000_000
)

// ErrImageHostOff means no public image host is configured
// (EMAIL_ASSETS_PUBLIC_URL), so images can't be uploaded.
var ErrImageHostOff = errors.New("marketing: no public host for email images")

// ImageStore writes a file to object storage.
type ImageStore interface {
	Upload(ctx context.Context, key string, r io.Reader, size int64, contentType string) (string, error)
}

// Library is the broadcast editor's team-wide library: uploaded images and
// saved blocks.
type Library struct {
	repo       repository.EmailLibraryRepository
	broadcasts repository.EmailBroadcastRepository
	store      ImageStore
	publicBase string
}

// NewLibrary builds the library. Images are stored through store and
// served from publicBase; either unset turns uploads off.
func NewLibrary(repo repository.EmailLibraryRepository, broadcasts repository.EmailBroadcastRepository, store ImageStore, publicBase string) *Library {
	return &Library{repo: repo, broadcasts: broadcasts, store: store, publicBase: strings.TrimRight(publicBase, "/")}
}

// imageTypes are the formats email clients show, by sniffed content type.
var imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif"}

// UploadImage stores a PNG, JPG or GIF on the public image host and adds it
// to the library. The same bytes uploaded again return the stored image.
func (l *Library) UploadImage(ctx context.Context, data []byte, alt, actor string) (*models.EmailImage, error) {
	if l.store == nil || l.publicBase == "" {
		return nil, ErrImageHostOff
	}
	if len(data) == 0 || len(data) > maxImageBytes {
		return nil, fmt.Errorf("%w: an image is up to 5 MB", ErrInvalid)
	}
	contentType := http.DetectContentType(data)
	ext, ok := imageTypes[contentType]
	if !ok {
		return nil, fmt.Errorf("%w: PNG, JPG or GIF only", ErrInvalid)
	}
	sum := sha256.Sum256(data)
	sha := hex.EncodeToString(sum[:])
	if im, err := l.repo.ImageBySHA(ctx, sha); err == nil {
		return im, nil
	}
	out, width, height, err := scaleDown(data, contentType)
	if err != nil {
		return nil, fmt.Errorf("%w: the image can't be used: %s", ErrInvalid, err.Error())
	}
	key := "email/" + sha + ext
	if _, err := l.store.Upload(ctx, key, bytes.NewReader(out), int64(len(out)), contentType); err != nil {
		return nil, err
	}
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	im := &models.EmailImage{
		ID: id, SHA256: sha, StorageKey: key, URL: l.publicBase + "/" + key,
		Width: width, Height: height, Bytes: len(out), ContentType: contentType,
		Alt: strings.TrimSpace(alt), UploadedBy: actor,
	}
	if err := l.repo.CreateImage(ctx, im); err != nil {
		return nil, err
	}
	return im, nil
}

// scaleDown returns the image at most maxImageWidth wide, re-encoded in its
// own format, and its size. A GIF is kept as it is, frames and all.
func scaleDown(data []byte, contentType string) ([]byte, int, int, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	// A small, highly compressed file can decode to gigabytes: refuse its
	// size before decoding it.
	if cfg.Width > maxImageSide || cfg.Height > maxImageSide || cfg.Width*cfg.Height > maxImagePixels {
		return nil, 0, 0, fmt.Errorf("%d×%d px is too large; at most %d px a side and %d megapixels", cfg.Width, cfg.Height, maxImageSide, maxImagePixels/1_000_000)
	}
	// Decoding proves the pixel data is whole, not just the header: a
	// truncated file never reaches the library. For a GIF this reads the
	// first frame; decoding every frame could take far more memory than the
	// size cap allows for one.
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, err
	}
	if contentType == "image/gif" || cfg.Width <= maxImageWidth {
		return data, cfg.Width, cfg.Height, nil
	}
	h := max(1, cfg.Height*maxImageWidth/cfg.Width)
	dst := image.NewRGBA(image.Rect(0, 0, maxImageWidth, h))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	var buf bytes.Buffer
	if contentType == "image/jpeg" {
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 85})
	} else {
		err = png.Encode(&buf, dst)
	}
	return buf.Bytes(), maxImageWidth, h, err
}

// ListImages pages the library newest first.
func (l *Library) ListImages(ctx context.Context, limit int, cursorAt time.Time, cursorID string) ([]models.EmailImage, error) {
	return l.repo.ListImages(ctx, limit, cursorAt, cursorID)
}

// SavedBlock is a saved block and how many broadcasts hold a copy.
type SavedBlock struct {
	models.EmailSavedBlock
	UsedIn int
}

// ListSavedBlocks returns the saved blocks by name with their use.
func (l *Library) ListSavedBlocks(ctx context.Context) ([]SavedBlock, error) {
	blocks, err := l.repo.ListSavedBlocks(ctx)
	if err != nil {
		return nil, err
	}
	use, err := l.broadcasts.SavedBlockUse(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SavedBlock, 0, len(blocks))
	for _, b := range blocks {
		out = append(out, SavedBlock{EmailSavedBlock: b, UsedIn: use[b.ID]})
	}
	return out, nil
}

// SavedBlockInput is a saved block's fields.
type SavedBlockInput struct {
	Name, Description, BlocksJSON string
}

func (in SavedBlockInput) apply(b *models.EmailSavedBlock) error {
	if strings.TrimSpace(in.Name) == "" {
		return fmt.Errorf("%w: name is required", ErrInvalid)
	}
	doc, err := broadcast.Parse([]byte(in.BlocksJSON))
	if err == nil {
		err = broadcast.Validate(doc)
	}
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	if len(doc) == 0 {
		return fmt.Errorf("%w: a saved block holds at least one block", ErrInvalid)
	}
	b.Name, b.Description, b.Blocks = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), json.RawMessage(in.BlocksJSON)
	return nil
}

// CreateSavedBlock saves blocks for reuse.
func (l *Library) CreateSavedBlock(ctx context.Context, in SavedBlockInput, actor string) (*SavedBlock, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	b := &models.EmailSavedBlock{ID: id, CreatedBy: actor, UpdatedBy: actor}
	if err := in.apply(b); err != nil {
		return nil, err
	}
	if err := l.repo.CreateSavedBlock(ctx, b); err != nil {
		return nil, err
	}
	return &SavedBlock{EmailSavedBlock: *b}, nil
}

// UpdateSavedBlock replaces a saved block. Broadcasts holding a copy keep
// theirs.
func (l *Library) UpdateSavedBlock(ctx context.Context, id string, in SavedBlockInput, actor string) (*SavedBlock, error) {
	b := &models.EmailSavedBlock{ID: id, UpdatedBy: actor}
	if err := in.apply(b); err != nil {
		return nil, err
	}
	if err := l.repo.UpdateSavedBlock(ctx, b); err != nil {
		return nil, err
	}
	use, err := l.broadcasts.SavedBlockUse(ctx)
	if err != nil {
		return nil, err
	}
	return &SavedBlock{EmailSavedBlock: *b, UsedIn: use[id]}, nil
}

// DeleteSavedBlock deletes a saved block; copies in broadcasts stay.
func (l *Library) DeleteSavedBlock(ctx context.Context, id string) error {
	return l.repo.DeleteSavedBlock(ctx, id)
}
