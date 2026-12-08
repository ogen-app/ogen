package zernio

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// ErrNotModified: an edit whose text equals the live post's; Telegram refuses
// it and nothing changes.
var ErrNotModified = errors.New("zernio: message is not modified")

// EditPost changes the text of a published post on one platform (Telegram:
// the message text, or the caption of a media post). accountID names the
// account the post went out on; Zernio refuses an ambiguous edit without it.
func (c *Client) EditPost(ctx context.Context, postID, platform, accountID, content string) error {
	if c == nil {
		return errors.New("zernio: client is disabled")
	}
	if postID == "" {
		return errors.New("zernio: postID is required")
	}
	body := map[string]string{"platform": platform, "content": content}
	if accountID != "" {
		body["accountId"] = accountID
	}
	err := c.do(ctx, http.MethodPost, "/posts/"+url.PathEscape(postID)+"/edit", nil, body, nil)
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.Status == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(apiErr.Message), "not modified") {
		return ErrNotModified
	}
	return err
}

// UnpublishPost deletes a published post from one platform. Telegram lets a
// bot delete its messages only within 48 hours of sending them.
func (c *Client) UnpublishPost(ctx context.Context, postID, platform, accountID string) error {
	if c == nil {
		return errors.New("zernio: client is disabled")
	}
	if postID == "" {
		return errors.New("zernio: postID is required")
	}
	body := map[string]string{"platform": platform}
	if accountID != "" {
		body["accountId"] = accountID
	}
	return c.do(ctx, http.MethodPost, "/posts/"+url.PathEscape(postID)+"/unpublish", nil, body, nil)
}
