// Package threadsplit breaks a long post into a thread, keeping every word:
// it writes a divider line between the thread's posts and makes the post a
// thread. Body is the shared core, used by the REST endpoint
// (POST /api/posts/:id/thread/split), by clone when a post is duplicated
// into a thread, and by the Post Assistant.
//
// A split is one version: the body before it is saved as a version with its
// post type, so restoring that version undoes the split. Join is the way
// back: it makes a thread one post of the platform's single type, saved the
// same way.
package threadsplit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/post_actions/internal/postaudit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
	"github.com/ogen-app/ogen/src/usecase/qualityauto"
)

var (
	// ErrPostNotFound is returned when the post does not exist.
	ErrPostNotFound = errors.New("post not found")
	// ErrNotEditable is returned for a post whose content is locked: it
	// is scheduled, published, or due for manual publishing.
	ErrNotEditable = errors.New("post is not in an editable state")
	// ErrNoBody is returned for a post with nothing written yet.
	ErrNoBody = errors.New("post has no body to split")
	// ErrAlreadyThread is returned for a post that is already a thread.
	ErrAlreadyThread = errors.New("post is already a thread")
	// ErrNoPostType is returned for a post with no post type yet: restoring
	// the version before the split could not make it single-message again.
	ErrNoPostType = errors.New("post has no post type")
	// ErrThreadsUnsupported is returned when the post's platform has no
	// thread post type, or the post has no platform.
	ErrThreadsUnsupported = errors.New("the post's platform does not publish threads")
	// ErrFitsOnePost is returned when the body fits one post, so there is
	// nothing to split.
	ErrFitsOnePost = errors.New("post fits in a single post")
	// ErrPostChanged is returned when the post was edited while the split
	// was being made.
	ErrPostChanged = errors.New("the post changed while it was being split; reload it and try again")
)

// TooLongError is a body that splits into more posts than a thread may have.
type TooLongError struct{ Posts, Max int }

func (e *TooLongError) Error() string {
	return fmt.Sprintf("the post splits into %d posts; a thread holds at most %d", e.Posts, e.Max)
}

// Trigger identifies which entry point split the post (recorded in the
// audit log and deciding the version's creator role).
const (
	TriggerAPI       = postaudit.TriggerAPI
	TriggerAssistant = postaudit.TriggerAssistant
)

// VersionNote marks the version a split saves.
const VersionNote = "Split into a thread"

// editableStatuses are the statuses whose content a split may rewrite,
// matching what restore allows. A planned post with a body is split like any
// other, and becomes a draft as every write of a body makes it (WithBody).
var editableStatuses = map[models.PostStatus]bool{
	models.PostStatusPlanned:         true,
	models.PostStatusDraft:           true,
	models.PostStatusReadyForPublish: true,
	models.PostStatusFailed:          true,
	models.PostStatusNotPublished:    true,
}

// Body is content as a thread body for posts of at most limit characters,
// with a divider line wherever one post ends (see
// platforms.InsertThreadBreaks), and the number of posts it holds. Every
// word is kept, with one exception: a post that had to be cut inside its
// Markdown (a single run of text longer than a post) is written as its
// flattened text, so that formatting goes. A body
// that would need more posts than a thread may have is a *TooLongError. A
// limit <= 0 leaves content as it is.
func Body(content string, limit int) (string, int, error) {
	body := platforms.InsertThreadBreaks(content, limit)
	n := len(platforms.SplitThread(body, limit))
	if maxPosts := platforms.GlobalLimits().MaxThreadSegments; n > maxPosts {
		return "", n, &TooLongError{Posts: n, Max: maxPosts}
	}
	return body, n, nil
}

// Options controls a single split.
type Options struct {
	// Actor is the user id recorded on the versions and the audit entry.
	Actor string
	// Trigger is TriggerAPI or TriggerAssistant.
	Trigger string
	// Body, when set, is the thread written in place of the post's own
	// words (the Post Assistant's "rewrite as a thread"). Its divider lines
	// are kept; only a post still over the limit gets more. Empty splits the
	// post's content as it is.
	Body string
	// Note is the thread version's note; empty is VersionNote.
	Note string
	// Source, when set, is the post Body was written from. A post whose body
	// or platform has changed since is ErrPostChanged, so a rewrite of older
	// text never replaces a newer edit.
	Source *Source
}

// Source is the body and platform a rewrite was written from.
type Source struct {
	Content    string
	PlatformID string
}

// Result is the outcome of a split.
type Result struct {
	// Post is the post as a thread.
	Post *models.Post
	// Posts is how many posts the thread holds.
	Posts int
	// PreviousVersionNumber is the version holding the post as it was;
	// restoring it undoes the split.
	PreviousVersionNumber int
	// VersionNumber is the version holding the thread.
	VersionNumber int
	// MediaOnFirstPost is how many attachments the thread's first post
	// carries: all of them.
	MediaOnFirstPost int
}

// Service splits posts into threads. Construct with New.
type Service struct {
	db          *bun.DB
	posts       repository.PostRepository
	platforms   repository.PlatformRepository
	attachments repository.PostAttachmentRepository
	logs        repository.PostLogRepository
	hub         eventhub.Hub
	quality     *qualityauto.Service
}

// New wires a split Service. logs and hub may be nil (audit / eventing
// disabled).
func New(
	db *bun.DB,
	posts repository.PostRepository,
	platformRepo repository.PlatformRepository,
	attachments repository.PostAttachmentRepository,
	logs repository.PostLogRepository,
	hub eventhub.Hub,
) *Service {
	return &Service{db: db, posts: posts, platforms: platformRepo, attachments: attachments, logs: logs, hub: hub}
}

// SetQualityAuto queues an automatic quality assessment after a split,
// which saves the thread as the newest version.
func (s *Service) SetQualityAuto(q *qualityauto.Service) {
	s.quality = q
}

// Split makes the post identified by postID a thread. The versions, the
// post, its attachments and the audit entry are written in one
// transaction. Errors are ErrPostNotFound, ErrNotEditable, ErrNoBody, ErrNoPostType,
// ErrAlreadyThread, ErrThreadsUnsupported, ErrFitsOnePost, *TooLongError,
// ErrPostChanged, or a repository failure.
func (s *Service) Split(ctx context.Context, postID string, opts Options) (*Result, error) {
	post, err := s.posts.GetByID(ctx, postID)
	if err != nil {
		return nil, postaudit.NotFound(err, ErrPostNotFound)
	}
	// The save below checks the row against post as read here, so a post
	// already changed since the rewrite began is caught now.
	if src := opts.Source; src != nil && (post.Content != src.Content || post.PlatformID != src.PlatformID) {
		return nil, ErrPostChanged
	}
	limit, err := s.check(ctx, post)
	if err != nil {
		return nil, err
	}
	body, n, err := Body(cmp.Or(opts.Body, post.Content), limit)
	if err != nil {
		return nil, err
	}
	if n < 2 {
		return nil, ErrFitsOnePost
	}
	atts, err := s.attachments.ListByPostID(ctx, post.ID)
	if err != nil {
		return nil, err
	}

	before := models.PostVersion{Content: post.Content, PlatformPostType: post.PlatformPostType}
	status := post.Status
	post.Content = body
	post.Status = status.WithBody(body)
	post.PlatformPostType = models.PostTypeThread
	update.ApplyThreadSegments(post, limit)
	post.UpdatedAt = time.Now().UTC()

	vs, err := s.save(ctx, post, status, before, change{
		actor: opts.Actor, trigger: opts.Trigger, note: cmp.Or(opts.Note, VersionNote),
		beforeNote: "Auto-saved before split into a thread",
		event:      models.PostLogEventThreadSplit,
		summary:    fmt.Sprintf("post split into a thread of %d posts", n),
		payload:    map[string]any{"posts": n},
		transition: "status changed when a split wrote the body",
	})
	if err != nil {
		return nil, err
	}
	res := &Result{Post: post, Posts: n, PreviousVersionNumber: vs.previous, VersionNumber: vs.current, MediaOnFirstPost: len(atts)}
	s.quality.Schedule(ctx, post, models.QualityTriggerVersion)
	postaudit.Publish(s.hub, post.ID, "post.thread_split", opts.Actor, map[string]any{
		"posts":                 n,
		"previousVersionNumber": res.PreviousVersionNumber,
		"versionNumber":         res.VersionNumber,
	})
	return res, nil
}

// check returns the thread limit of the post's platform, or why the post
// can't be split.
func (s *Service) check(ctx context.Context, post *models.Post) (int, error) {
	switch {
	case !editableStatuses[post.Status]:
		return 0, fmt.Errorf("%w: %s", ErrNotEditable, post.Status)
	case strings.TrimSpace(post.Content) == "":
		return 0, ErrNoBody
	case post.IsThread():
		return 0, ErrAlreadyThread
	case post.PlatformPostType == "":
		return 0, ErrNoPostType
	}
	platform, err := s.platformOf(ctx, post)
	if err != nil {
		return 0, err
	}
	limit := update.ThreadLimitOf(platform)
	if limit <= 0 {
		return 0, ErrThreadsUnsupported
	}
	return limit, nil
}

// platformOf is the post's platform, or ErrThreadsUnsupported when the post
// has none or its platform has no thread post type.
func (s *Service) platformOf(ctx context.Context, post *models.Post) (*models.Platform, error) {
	platform := post.Platform
	if platform == nil && post.PlatformID != "" {
		p, err := s.platforms.GetByID(ctx, post.PlatformID)
		if err != nil {
			return nil, postaudit.NotFound(err, ErrThreadsUnsupported)
		}
		platform = p
	}
	if platform == nil {
		return nil, ErrThreadsUnsupported
	}
	if _, ok := platform.PostTypes[models.PostTypeThread]; !ok {
		return nil, ErrThreadsUnsupported
	}
	return platform, nil
}

// splitColumns are the post columns a split writes. The rest of the row
// (title, sources, schedule, ...) may have been edited since the post was
// read, so it is left as it is in the table.
var splitColumns = []string{"content", "platform_post_type", "thread_segments", "status", "updated_at", "updated_by"}

// versions are the numbers of the versions a save left: the one holding the
// post as it was, which restoring undoes the change, and the one holding it
// as it is now.
type versions struct{ previous, current int }

// change is what a split or a join records: who made it and from where,
// the notes of the versions before and after it, its audit entry, and the
// summary of the status change it makes when it turns a planned post into
// a draft.
type change struct {
	actor, trigger   string
	note, beforeNote string
	event            models.PostLogEventType
	summary          string
	payload          map[string]any
	transition       string
}

// save writes a split or a join under the post's row lock: the post as it
// was, as a version with its type unless the latest version already holds
// both; the post as it is now as the next version; the changed columns of
// the post; its attachments, taken off any thread post; and the audit entry.
// A post whose status, body, platform or type changed since it was read is
// ErrPostChanged. status is the post's status as it was read, before writing
// a body made a planned post a draft.
func (s *Service) save(ctx context.Context, post *models.Post, status models.PostStatus, before models.PostVersion, c change) (versions, error) {
	var vs versions
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var live struct {
			Status           models.PostStatus `bun:"status"`
			Content          string            `bun:"content"`
			PlatformID       string            `bun:"platform_id"`
			PlatformPostType string            `bun:"platform_post_type"`
		}
		if err := tx.NewRaw(`SELECT status, content, COALESCE(platform_id, '') AS platform_id, COALESCE(platform_post_type, '') AS platform_post_type FROM posts WHERE id = ? AND tenant_id = ? FOR UPDATE`,
			post.ID, post.TenantID).Scan(ctx, &live); err != nil {
			return postaudit.NotFound(err, ErrPostNotFound)
		}
		if live.Status != status || live.Content != before.Content ||
			live.PlatformID != post.PlatformID || live.PlatformPostType != before.PlatformPostType {
			return ErrPostChanged
		}
		latest, err := postaudit.LatestVersion(ctx, tx, post.ID)
		if err != nil {
			return err
		}

		next := 1
		if latest != nil {
			next = latest.VersionNumber + 1
		}
		if latest != nil && latest.Content == before.Content && latest.PlatformPostType == before.PlatformPostType {
			vs.previous = latest.VersionNumber
		} else {
			before.PostID, before.VersionNumber = post.ID, next
			before.Note, before.Creator, before.CreatedBy = c.beforeNote, postaudit.CreatorUser, c.actor
			if err := postaudit.InsertVersion(ctx, tx, &before); err != nil {
				return err
			}
			vs.previous = next
			next++
		}
		if err := postaudit.InsertVersion(ctx, tx, &models.PostVersion{
			PostID: post.ID, VersionNumber: next, Content: post.Content, PlatformPostType: post.PlatformPostType,
			Note: c.note, Creator: postaudit.CreatorFor(c.trigger), CreatedBy: c.actor,
		}); err != nil {
			return err
		}
		vs.current = next

		post.MarkEdited(ctx)
		if _, err := tx.NewUpdate().Model(post).Column(splitColumns...).WherePK().Exec(ctx); err != nil {
			return err
		}
		if err := postaudit.ClearSegmentIndexes(ctx, tx, post.ID); err != nil {
			return err
		}
		return s.audit(ctx, tx, post, status, vs, c)
	})
	return vs, err
}

// audit appends the split's or join's entry to the post's log and, when it
// turned a planned post into a draft, the status change, from status to the
// post's status now. Without a log repository it writes nothing.
func (s *Service) audit(ctx context.Context, tx bun.Tx, post *models.Post, status models.PostStatus, vs versions, c change) error {
	if s.logs == nil {
		return nil
	}
	payload := maps.Clone(c.payload)
	if payload == nil {
		payload = map[string]any{}
	}
	payload["previous_version_number"] = vs.previous
	payload["version_number"] = vs.current
	payload["trigger"] = c.trigger
	entry, err := postaudit.NewLog(post.ID, c.event, c.actor, c.summary, payload)
	if err != nil {
		return err
	}
	if err := s.logs.AppendTx(ctx, tx, entry); err != nil {
		return err
	}
	if post.Status == status {
		return nil
	}
	transition, err := postaudit.NewLog(post.ID, models.PostLogEventStateTransition, c.actor,
		c.transition, map[string]any{"trigger": c.trigger})
	if err != nil {
		return err
	}
	to := post.Status
	transition.FromStatus, transition.ToStatus = &status, &to
	return s.logs.AppendTx(ctx, tx, transition)
}

// TakesThreads reports whether p publishes thread posts.
func TakesThreads(p *models.Platform) bool {
	if p == nil {
		return false
	}
	_, ok := p.PostTypes[models.PostTypeThread]
	return ok && update.ThreadLimitOf(p) > 0
}

// SplitsOnCopy reports whether a copy of src to p should be a thread: p
// publishes threads, src is a single post, and its text is longer than one
// post of the type the copy would have on p.
func SplitsOnCopy(src *models.Post, p *models.Platform) bool {
	if src.IsThread() || !TakesThreads(p) {
		return false
	}
	postType := src.PlatformPostType
	if _, ok := p.PostTypes[postType]; !ok {
		postType = "text-post"
	}
	limit := p.TextConstraints.ContentLimitFor(postType)
	return limit > 0 && platforms.VisibleLen(src.Content) > limit
}
