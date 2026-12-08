// Package liveedit changes a post that is already live on its network: edit
// its text, or delete it from the chat. Only Telegram allows either today.
// Both bypass the published-post lock on purpose, through their own calls,
// and record what happened as post versions.
package liveedit

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
)

var (
	// ErrNotLive: the post isn't published through Zernio.
	ErrNotLive = errors.New("post_not_live")
	// ErrUnsupported: the post's network can't change a live post.
	ErrUnsupported = errors.New("live_edit_unsupported")
	// ErrUnchanged: the text equals the live post's.
	ErrUnchanged = errors.New("live_edit_unchanged")
	// ErrEmpty: the edit would leave the post with no text.
	ErrEmpty = errors.New("live_edit_empty")
	// ErrWindowPassed: the post is too old to delete from its chat.
	ErrWindowPassed = errors.New("unpublish_window_passed")
	// ErrAlreadyUnpublished: the post was already deleted from its chat.
	ErrAlreadyUnpublished = errors.New("already_unpublished")
)

// TooLongError: the edit is over the post type's limit.
type TooLongError struct{ Limit, Length int }

func (e *TooLongError) Error() string { return "max_content_chars" }

// Zernio is the part of the Zernio client the service uses.
type Zernio interface {
	EditPost(ctx context.Context, postID, platform, accountID, content string) error
	UnpublishPost(ctx context.Context, postID, platform, accountID string) error
}

// Posts writes the changed columns of a post still live under the same Zernio
// post; repository.LivePostRepository satisfies it.
type Posts interface {
	UpdateLive(ctx context.Context, post *models.Post, heldID string, columns ...string) (bool, error)
}

// ErrMovedOn: the post changed while the network was being updated (deleted,
// or deleted from the chat by another request), so Ogen didn't save over it.
var ErrMovedOn = errors.New("post_changed")

// Versions saves post versions; repository.PostVersionRepository satisfies it.
type Versions interface {
	CreateNext(ctx context.Context, version *models.PostVersion) error
}

// Version notes of the live changes.
const (
	NoteBeforeLiveEdit = "Before the live edit"
	NoteLiveEdited     = "Edited on Telegram"
)

// Service edits and deletes live posts.
type Service struct {
	Zernio   Zernio
	Posts    Posts
	Versions Versions
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// check returns the post's platform when its live copy can be changed.
func check(post *models.Post) (*models.Platform, error) {
	if post.Status != models.PostStatusPublished || post.PublisherPostID == "" {
		return nil, ErrNotLive
	}
	if post.Platform == nil || !post.Platform.LiveEditSupported || post.Platform.ZernioID != platforms.ZernioTelegram {
		return nil, ErrUnsupported
	}
	if post.UnpublishedAt != nil {
		return nil, ErrAlreadyUnpublished
	}
	return post.Platform, nil
}

// Edit replaces the live post's text with content (the editor's Markdown)
// and keeps it as the post's text. Media can't change on Telegram.
func (s *Service) Edit(ctx context.Context, post *models.Post, content string) error {
	p, err := check(post)
	if err != nil {
		return err
	}
	if strings.TrimSpace(content) == "" {
		return ErrEmpty
	}
	if content == post.Content {
		return ErrUnchanged
	}
	if limit := p.TextConstraints.ContentLimitFor(post.PlatformPostType); limit > 0 {
		if n := platforms.TelegramVisibleLen(content); n > limit {
			return &TooLongError{Limit: limit, Length: n}
		}
	}
	if err := s.version(ctx, post, post.Content, NoteBeforeLiveEdit); err != nil {
		return err
	}
	err = s.Zernio.EditPost(ctx, post.PublisherPostID, p.ZernioID, accountOf(post, p.ZernioID), platforms.TelegramHTML(content))
	if errors.Is(err, zernio.ErrNotModified) {
		return ErrUnchanged
	}
	if err != nil {
		return err
	}
	post.Content = content
	post.UpdatedAt = s.now()
	ok, err := s.Posts.UpdateLive(ctx, post, post.PublisherPostID, "content", "updated_at")
	if err != nil {
		return err
	}
	if !ok {
		return ErrMovedOn
	}
	return s.version(ctx, post, content, NoteLiveEdited)
}

// Unpublish deletes the live post from its chat. The post stays published in
// Ogen, marked with when it was deleted.
func (s *Service) Unpublish(ctx context.Context, post *models.Post) error {
	p, err := check(post)
	if err != nil {
		return err
	}
	now := s.now()
	if platforms.TelegramUnpublishUntil(post.PublishedAt, now) == nil {
		return ErrWindowPassed
	}
	if err := s.Zernio.UnpublishPost(ctx, post.PublisherPostID, p.ZernioID, accountOf(post, p.ZernioID)); err != nil {
		return err
	}
	post.UnpublishedAt = &now
	post.UpdatedAt = now
	ok, err := s.Posts.UpdateLive(ctx, post, post.PublisherPostID, "unpublished_at", "updated_at")
	if err != nil {
		return err
	}
	if !ok {
		return ErrMovedOn
	}
	return nil
}

func (s *Service) version(ctx context.Context, post *models.Post, content, note string) error {
	id, err := models.NewID()
	if err != nil {
		return err
	}
	return s.Versions.CreateNext(ctx, &models.PostVersion{
		ID:      id,
		PostID:  post.ID,
		Content: content,
		Note:    note,
		Creator: models.PostVersionCreatorUser,
	})
}

// accountOf is the Zernio account the post went out on: the one it names, or
// the one Zernio reported for the platform when it was auto-selected.
func accountOf(post *models.Post, platform string) string {
	if post.SocialAccountID != "" {
		return post.SocialAccountID
	}
	var outcomes []zernio.PlatformOutcome
	if json.Unmarshal([]byte(post.PublishedResults), &outcomes) == nil {
		for _, o := range outcomes {
			if o.Platform == platform && o.AccountID != "" {
				return o.AccountID
			}
		}
	}
	return ""
}
