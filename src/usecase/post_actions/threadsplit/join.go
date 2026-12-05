package threadsplit

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/usecase/post_actions/internal/postaudit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// ErrNotThread is returned when joining a post that isn't a thread.
var ErrNotThread = errors.New("post is not a thread")

// JoinNote marks the version a join saves.
const JoinNote = "Joined into one post"

// JoinOptions controls a single join.
type JoinOptions struct {
	// Actor is the user id recorded on the versions and the audit entry.
	Actor string
	// Trigger is TriggerAPI or TriggerAssistant.
	Trigger string
	// Body, when set, is the post written in place of the thread's own
	// words (the Post Assistant's "make it one post"). Empty joins the
	// thread's posts as they are.
	Body string
	// Note is the joined version's note; empty is JoinNote.
	Note string
	// Source, when set, is the post Body was written from; see
	// Options.Source.
	Source *Source
}

// JoinResult is the outcome of a join.
type JoinResult struct {
	// Post is the post as a single post.
	Post *models.Post
	// PreviousVersionNumber is the version holding the thread; restoring it
	// undoes the join.
	PreviousVersionNumber int
	// VersionNumber is the version holding the single post.
	VersionNumber int
}

// Join makes the thread identified by postID one post: its divider lines go,
// and it takes the platform's single post type it had before it was a
// thread, or else the one its media fits. As with a split, the thread is
// saved as a version with its type first, so restoring that version undoes
// the join. Errors are ErrPostNotFound, ErrNotEditable, ErrNoBody,
// ErrNotThread, ErrThreadsUnsupported, ErrPostChanged, or a repository
// failure.
func (s *Service) Join(ctx context.Context, postID string, opts JoinOptions) (*JoinResult, error) {
	post, err := s.posts.GetByID(ctx, postID)
	if err != nil {
		return nil, postaudit.NotFound(err, ErrPostNotFound)
	}
	if src := opts.Source; src != nil && (post.Content != src.Content || post.PlatformID != src.PlatformID) {
		return nil, ErrPostChanged
	}
	switch {
	case !editableStatuses[post.Status]:
		return nil, fmt.Errorf("%w: %s", ErrNotEditable, post.Status)
	case strings.TrimSpace(post.Content) == "":
		return nil, ErrNoBody
	case !post.IsThread():
		return nil, ErrNotThread
	}
	platform, err := s.platformOf(ctx, post)
	if err != nil {
		return nil, err
	}
	atts, err := s.attachments.ListByPostID(ctx, post.ID)
	if err != nil {
		return nil, err
	}
	previous, err := s.lastSingleType(ctx, post.ID)
	if err != nil {
		return nil, err
	}

	before := models.PostVersion{Content: post.Content, PlatformPostType: post.PlatformPostType}
	status := post.Status
	post.Content = JoinBody(cmp.Or(opts.Body, post.Content))
	post.Status = status.WithBody(post.Content)
	post.PlatformPostType = SingleType(platform, previous, atts)
	update.ApplyThreadSegments(post, 0)
	post.UpdatedAt = time.Now().UTC()

	vs, err := s.save(ctx, post, status, before, change{
		actor: opts.Actor, trigger: opts.Trigger, note: cmp.Or(opts.Note, JoinNote),
		beforeNote: "Auto-saved before joined into one post",
		event:      models.PostLogEventThreadJoined,
		summary:    "thread joined into one " + post.PlatformPostType,
		payload:    map[string]any{"post_type": post.PlatformPostType},
		transition: "status changed when a join wrote the body",
	})
	if err != nil {
		return nil, err
	}
	s.quality.Schedule(ctx, post, models.QualityTriggerVersion)
	postaudit.Publish(s.hub, post.ID, "post.thread_joined", opts.Actor, map[string]any{
		"postType":              post.PlatformPostType,
		"previousVersionNumber": vs.previous,
		"versionNumber":         vs.current,
	})
	return &JoinResult{Post: post, PreviousVersionNumber: vs.previous, VersionNumber: vs.current}, nil
}

// JoinBody is a thread body as one post: its posts in order, a paragraph
// apart, without the divider lines between them.
func JoinBody(body string) string {
	segs := platforms.SplitThread(body, 0)
	parts := make([]string, len(segs))
	for i, seg := range segs {
		parts[i] = seg.Content
	}
	return strings.Join(parts, "\n\n")
}

// SingleType is the post type a thread joined into one post takes on p: the
// single type it last had (previous), when p still has it and the post's
// media fit it, or else video, image post or text post, whichever p has and
// the media fit first. Media that fit none still get a type p has, which
// the ready gate then names.
func SingleType(p *models.Platform, previous string, atts []models.PostAttachment) string {
	has := func(slug string) bool {
		_, ok := p.PostTypes[slug]
		return ok && slug != "" && slug != models.PostTypeThread
	}
	candidates := []string{previous, "video", "image-post", "text-post"}
	for _, slug := range candidates {
		if has(slug) && mediaFits(slug, atts) {
			return slug
		}
	}
	if has(previous) {
		return previous
	}
	types := maps.Clone(p.PostTypes)
	delete(types, models.PostTypeThread)
	if _, ok := types["text-post"]; ok || len(types) == 0 {
		return "text-post"
	}
	return slices.Min(slices.Collect(maps.Keys(types)))
}

// mediaFits reports whether atts are as many and of the kinds the post type
// slug takes. A type without a rule takes any.
func mediaFits(slug string, atts []models.PostAttachment) bool {
	rule, ok := platforms.RuleFor(slug)
	if !ok {
		return true
	}
	if n := len(atts); n < rule.MinAttachments || (rule.MaxAttachments >= 0 && n > rule.MaxAttachments) {
		return false
	}
	if rule.AllowedKinds == nil {
		return true
	}
	for _, a := range atts {
		if kind := platforms.AttachmentKind(a.MimeType); kind != "" && !slices.Contains(rule.AllowedKinds, kind) {
			return false
		}
	}
	return true
}

// lastSingleType is the post type of the post's newest version that wasn't
// a thread, or "" when it has none.
func (s *Service) lastSingleType(ctx context.Context, postID string) (string, error) {
	var slug string
	err := s.db.NewSelect().
		Model((*models.PostVersion)(nil)).
		Column("pv.platform_post_type").
		Where("pv.post_id = ?", postID).
		Where("pv.platform_post_type IS NOT NULL AND pv.platform_post_type NOT IN ('', ?)", models.PostTypeThread).
		OrderExpr("pv.version_number DESC").
		Limit(1).
		Scan(ctx, &slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return slug, err
}
