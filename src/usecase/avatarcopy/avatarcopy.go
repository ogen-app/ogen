// Package avatarcopy keeps a small copy of each connected social account's
// picture in our storage. The picture Zernio reports is a link to the
// platform's CDN that expires (LinkedIn's `e=`, Meta's `oe=`), and Zernio keeps
// sending the link it got at connect, so a link stored as-is goes dead within
// days. The copy is made while the link is fresh: on the sync right after a
// connect, and again whenever Zernio reports a new link.
package avatarcopy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/netguard"
	imageclient "github.com/ogen-app/ogen/src/transport/grpc/client/image"
)

const (
	// MaxLongEdge caps the copy's longer side, in px: twice the largest
	// avatar the app draws, so it stays sharp on a high-density screen.
	MaxLongEdge = 256
	// maxSourceBytes caps the picture we download. Platform avatars are tens
	// of KB; anything near this is not an avatar.
	maxSourceBytes = 5 << 20
	// batch caps the copies one pass makes for a tenant, so a sync tick stays
	// short; the rest wait for the next tick.
	batch = 5
	// maxFailures is how many failed copies a link gets before it is left
	// alone. A link that 403s once (expired) fails every time.
	maxFailures = 3
	// copyTimeout caps one copy: download, upload, render.
	copyTimeout = 30 * time.Second
	// cleanupTimeout caps deleting an object no account recorded.
	cleanupTimeout = 5 * time.Second
	// transferTTL is how long image-service has to read the download and
	// write the copy through their presigned URLs.
	transferTTL = 5 * time.Minute
)

// Renderer writes a scaled still JPEG/PNG copy of a stored image. Implemented
// by *imageclient.Client.
type Renderer interface {
	RenderPreview(ctx context.Context, opts imageclient.RenderPreviewOptions) (*imageclient.RenderPreviewResult, error)
}

// Fetcher downloads a picture: its bytes and content type.
type Fetcher interface {
	Fetch(ctx context.Context, rawURL string) ([]byte, string, error)
}

// Service copies account pictures. A nil *Service copies nothing.
type Service struct {
	repo     repository.AvatarCopyRepository
	store    storage.Storage
	renderer Renderer
	fetcher  Fetcher
}

// New returns a Service, or nil when storage or the renderer is not wired.
// The picture is downloaded through an SSRF-guarded client: the link comes
// from a third party, and image-service, which would otherwise fetch it,
// sits on the private network.
func New(repo repository.AvatarCopyRepository, store storage.Storage, renderer Renderer) *Service {
	if repo == nil || store == nil || renderer == nil {
		return nil
	}
	return &Service{repo: repo, store: store, renderer: renderer, fetcher: httpFetcher{client: netguard.SafeClient(copyTimeout)}}
}

// CopyPending copies the pictures of the tenant's accounts (the tenant in
// ctx) whose current link has no copy yet. A failed copy is counted against
// its link and logged; only a failed backlog read is returned.
func (s *Service) CopyPending(ctx context.Context) error {
	if s == nil {
		return nil
	}
	accounts, err := s.repo.ListAvatarBacklog(ctx, maxFailures, batch)
	if err != nil {
		return fmt.Errorf("avatarcopy: list backlog: %w", err)
	}
	for i := range accounts {
		if ctx.Err() != nil {
			return nil // the rest wait for the next pass
		}
		s.copyOne(ctx, &accounts[i])
	}
	return nil
}

// copyOne copies one account's picture and records it, then deletes the copy
// it replaces. When the link changed meanwhile the new copy is dropped and the
// next pass copies the new link.
func (s *Service) copyOne(ctx context.Context, acc *models.SocialAccount) {
	source := acc.SourceAvatarURL
	log := func(msg string, err error) {
		slog.WarnContext(ctx, msg, logging.AttrComponent, "avatarcopy",
			"account_id", acc.ID, "platform", acc.Platform, logging.AttrError, err)
	}
	key, err := s.copy(ctx, acc.ID, source)
	if err != nil {
		log("account picture not copied", err)
		if err := s.repo.RecordAvatarCopyFailure(ctx, acc.ID, source); err != nil {
			log("account picture failure not recorded", err)
		}
		return
	}
	set, err := s.repo.SetAvatarCopy(ctx, acc.ID, source, key)
	if err != nil {
		log("account picture copy not recorded", err)
		s.delete(ctx, key)
		return
	}
	if !set {
		s.delete(ctx, key)
		return
	}
	if acc.AvatarKey != "" && acc.AvatarKey != key {
		s.delete(ctx, acc.AvatarKey)
	}
}

// copy downloads the picture at source, has image-service write a scaled copy
// of it, and returns the copy's key. The download is staged in storage for
// image-service to read and deleted afterwards; on failure nothing is left.
func (s *Service) copy(ctx context.Context, accountID, source string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, copyTimeout)
	defer cancel()
	if err := checkURL(source); err != nil {
		return "", err
	}
	data, contentType, err := s.fetcher.Fetch(ctx, source)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(http.DetectContentType(data), "image/") {
		return "", fmt.Errorf("avatarcopy: not an image (%s)", contentType)
	}
	nonce, err := models.NewID()
	if err != nil {
		return "", err
	}
	// Each copy gets its own keys, so a copy that fails or loses a race only
	// ever deletes its own objects.
	base := storage.TenantKey(ctx, "social-accounts/"+accountID+"/avatar."+nonce)
	srcKey, key := base+".src", base
	if _, err := s.store.Upload(ctx, srcKey, bytes.NewReader(data), int64(len(data)), contentType); err != nil {
		return "", fmt.Errorf("avatarcopy: stage download: %w", err)
	}
	defer s.delete(ctx, srcKey)
	if err := s.render(ctx, srcKey, key); err != nil {
		s.delete(ctx, key)
		return "", err
	}
	return key, nil
}

func (s *Service) render(ctx context.Context, srcKey, destKey string) error {
	getURL, err := s.store.PresignedGetURL(ctx, srcKey, transferTTL)
	if err != nil {
		return fmt.Errorf("avatarcopy: presign get: %w", err)
	}
	putURL, err := s.store.PresignedPutURL(ctx, destKey, "", transferTTL)
	if err != nil {
		return fmt.Errorf("avatarcopy: presign put: %w", err)
	}
	if _, err := s.renderer.RenderPreview(ctx, imageclient.RenderPreviewOptions{
		SourceURL: getURL, DestPutURL: putURL, MaxLongEdge: MaxLongEdge,
	}); err != nil {
		return fmt.Errorf("avatarcopy: render: %w", err)
	}
	return nil
}

// delete removes an object on its own short deadline, detached from ctx's, so
// a copy whose time ran out still cleans up.
func (s *Service) delete(ctx context.Context, key string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	if err := s.store.Delete(ctx, key); err != nil {
		slog.WarnContext(ctx, "account picture object not deleted", logging.AttrComponent, "avatarcopy",
			"key", key, logging.AttrError, err)
	}
}

// checkURL accepts only an absolute http(s) link.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("avatarcopy: bad link: %w", err)
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return errors.New("avatarcopy: link is not http(s)")
	}
	return nil
}

// httpFetcher downloads over an SSRF-guarded client.
type httpFetcher struct{ client *http.Client }

func (f httpFetcher) Fetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("avatarcopy: download: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("avatarcopy: download: status %d", resp.StatusCode)
	}
	// One byte past the cap tells an oversized picture from one at the cap.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("avatarcopy: download: %w", err)
	}
	if len(data) > maxSourceBytes {
		return nil, "", fmt.Errorf("avatarcopy: picture over %d bytes", maxSourceBytes)
	}
	return data, resp.Header.Get("Content-Type"), nil
}
