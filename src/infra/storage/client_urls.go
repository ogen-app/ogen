package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/kernel/config"
)

// ClientURLs mints the object URLs handed to clients that may only reach our
// own domains, such as a published Figma plugin, whose network allow-list
// cannot include R2's S3 API host (and R2 presigned URLs work on no other).
type ClientURLs interface {
	// PutURL returns a URL the client PUTs one object of contentType and at
	// most maxBytes to, valid for ttl.
	PutURL(ctx context.Context, key, contentType string, maxBytes int64, ttl time.Duration) (string, error)
	// GetURL returns a URL the client loads the object from: the same URL for
	// every read within window, valid at least ttl after any of them.
	GetURL(ctx context.Context, key string, window, ttl time.Duration) (string, error)
	// MaxPutBytes is the largest object one PutURL can carry, or 0 for no
	// limit beyond the caller's own.
	MaxPutBytes() int64
}

// NewClientURLs returns the signed asset URLs of the Worker at
// ASSETS_SIGNED_URL_BASE when it is configured, and otherwise the storage's own
// presigned URLs. It returns nil when store is nil (storage disabled).
func NewClientURLs(cfg *config.Config, store Storage) ClientURLs {
	if store == nil {
		return nil
	}
	if cfg.AssetsSignedURLBase == "" {
		return PresignedClientURLs(store)
	}
	return &SignedURLs{
		base:     strings.TrimRight(cfg.AssetsSignedURLBase, "/"),
		key:      []byte(cfg.AssetsSigningKey),
		maxBytes: cfg.AssetsMaxPutBytes,
		now:      time.Now,
	}
}

// PresignedClientURLs serves client URLs straight from store's presigns, for
// deployments without the assets Worker. It returns nil when store is nil.
func PresignedClientURLs(store Storage) ClientURLs {
	if store == nil {
		return nil
	}
	return presignedURLs{store: store}
}

// presignedURLs binds no size limit: a presigned PUT carries none.
type presignedURLs struct {
	store Storage
}

func (p presignedURLs) PutURL(ctx context.Context, key, contentType string, _ int64, ttl time.Duration) (string, error) {
	return p.store.PresignedPutURL(ctx, key, contentType, ttl)
}

func (p presignedURLs) GetURL(ctx context.Context, key string, window, ttl time.Duration) (string, error) {
	return p.store.CacheableGetURL(ctx, key, window, ttl)
}

func (presignedURLs) MaxPutBytes() int64 { return 0 }

// SignedURLs mints URLs on the assets Worker (workers/assets), which serves the
// bucket through an R2 binding on our own domain. A URL carries its claims in
// the query and an HMAC-SHA256 over them, keyed with a secret the Worker
// shares; the Worker refuses any request the claims do not allow:
//
//	<base>/<key>?m=PUT&exp=<unix>&ct=<content type>&max=<bytes>&sig=<sig>
//	<base>/<key>?m=GET&exp=<unix>&sig=<sig>
//
// sig is the unpadded base64url HMAC of
// "v1\n<m>\n<key>\n<exp>\n<ct>\n<max>", with ct and max empty on a GET.
type SignedURLs struct {
	base     string
	key      []byte
	maxBytes int64
	now      func() time.Time
}

func (s *SignedURLs) PutURL(_ context.Context, key, contentType string, maxBytes int64, ttl time.Duration) (string, error) {
	if contentType == "" {
		return "", errors.New("storage: signed put needs a content type")
	}
	if maxBytes <= 0 {
		return "", errors.New("storage: signed put needs a size limit")
	}
	if s.maxBytes > 0 {
		maxBytes = min(maxBytes, s.maxBytes)
	}
	exp := s.now().Add(ttl).Unix()
	return s.url(http.MethodPut, key, exp, contentType, strconv.FormatInt(maxBytes, 10)), nil
}

// GetURL expires window+ttl after the start of the current window, as
// CacheableGetURL does, so every read in a window gets the same URL. The Worker
// tells the browser to cache the object until then.
func (s *SignedURLs) GetURL(_ context.Context, key string, window, ttl time.Duration) (string, error) {
	start := s.now()
	if window > 0 {
		start = start.Truncate(window)
	}
	exp := start.Add(window + ttl).Unix()
	return s.url(http.MethodGet, key, exp, "", ""), nil
}

func (s *SignedURLs) MaxPutBytes() int64 { return s.maxBytes }

func (s *SignedURLs) url(method, key string, exp int64, contentType, maxBytes string) string {
	expStr := strconv.FormatInt(exp, 10)
	q := url.Values{"m": {method}, "exp": {expStr}}
	if method == http.MethodPut {
		q.Set("ct", contentType)
		q.Set("max", maxBytes)
	}
	q.Set("sig", SignAssetURL(s.key, method, key, expStr, contentType, maxBytes))
	return s.base + "/" + escapeKey(key) + "?" + q.Encode()
}

// SignAssetURL is the signature an assets Worker URL carries for these claims.
// Exported for the shared test vectors in workers/assets/testdata.
func SignAssetURL(secret []byte, method, key, exp, contentType, maxBytes string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("v1\n" + method + "\n" + key + "\n" + exp + "\n" + contentType + "\n" + maxBytes))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// escapeKey escapes each segment of key, keeping its slashes.
func escapeKey(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}
