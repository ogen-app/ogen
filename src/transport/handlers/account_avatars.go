package handlers

import (
	"context"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/storage"
)

// avatarLinks mints the links to the stored copies of account pictures
// (social_accounts.avatar_key). A response never carries the platform's own
// link, which expires: an account with no copy reads an empty avatar_url, and
// clients draw its initial. The zero value mints none.
type avatarLinks struct {
	store      storage.Storage
	publicRead bool
}

// url returns a link to the copy at key, or "" when there is none.
func (l avatarLinks) url(ctx context.Context, key string) string {
	if u := objectURL(ctx, l.store, l.publicRead, key); u != nil {
		return *u
	}
	return ""
}

// decoratePosts fills the picture link of each post's hydrated account. Every
// response that returns a post read with its account goes through it.
func (l avatarLinks) decoratePosts(ctx context.Context, posts ...*models.Post) {
	for _, p := range posts {
		if p != nil && p.SocialAccount != nil {
			p.SocialAccount.AvatarURL = l.url(ctx, p.SocialAccount.AvatarKey)
		}
	}
}
