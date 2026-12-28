// Package clone implements the shared "clone a Post" operation.
// It is the single source of truth used by both the REST
// endpoint (POST /api/posts/:id/clone) and the Post Assistant's
// clonePost tool, so the two entry points can never drift.
//
// A clone is a fresh draft in the source's campaign and phase; a planned
// source's copy takes its draft_thesis notes and stays planned until it
// has a body.
// Content is copied verbatim unless the caller supplies an override
// (the assistant passes AI-adapted content when cloning across
// platforms). Attachments are deep-copied in object storage so the
// clone and its source have fully independent blob lifecycles.
package clone

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
	"github.com/ogen-app/ogen/src/usecase/post_actions/internal/postaudit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// ErrSourceNotFound is returned when the post being cloned does not exist.
var ErrSourceNotFound = errors.New("source post not found")

// ErrInvalidPlatform is returned when a requested target platform does
// not exist or has no usable post types.
var ErrInvalidPlatform = errors.New("invalid target platform")

// ErrStorageUnavailable is returned when the source has attachments to
// copy but no object storage is configured — cloning would otherwise
// create attachment rows pointing at blobs that were never copied.
var ErrStorageUnavailable = errors.New("cannot clone attachments without object storage")

// ErrAccountInPiece is returned for a copy with RefuseAccountInPiece whose
// account already has a post in the set.
var ErrAccountInPiece = piece.ErrAccountInPiece

// ErrLinkUnavailable is returned for a linked clone when the service has no
// sets wired.
var ErrLinkUnavailable = errors.New("linked copies are not available")

// Trigger identifies which entry point initiated a clone (recorded in
// the audit log).
const (
	TriggerAPI       = postaudit.TriggerAPI
	TriggerAssistant = postaudit.TriggerAssistant
)

// Options controls a single clone. The zero value copies nothing; use
// DefaultOptions to start from a full copy.
type Options struct {
	// Actor is the user id (or models.ActorSystem) recorded as the
	// clone's creator and on the audit entry. Required.
	Actor string
	// Trigger is TriggerAPI or TriggerAssistant.
	Trigger string

	// TargetPlatformID overrides the platform; "" keeps the source's.
	TargetPlatformID string
	// TargetPostType overrides the post type; "" keeps the source's (or
	// falls back to the target platform's default when incompatible).
	TargetPostType string
	// TargetSocialAccountID is the account the copy goes out through (another
	// Telegram chat, say); "" leaves it unset, as for every copy before.
	TargetSocialAccountID string
	// ContentOverride replaces the cloned content when non-nil. The
	// assistant sets this to platform-adapted content.
	ContentOverride *string
	// ScheduledAt dates the copy; nil leaves it without a date.
	ScheduledAt *time.Time
	// AdaptedFromVersionID is the version of the set's original a linked
	// copy records as made from, when the caller has snapshotted it; empty
	// snapshots it in the copy's transaction.
	AdaptedFromVersionID string
	// RefuseAccountInPiece fails a linked copy with ErrAccountInPiece when a
	// post of the set already goes out through its account (its platform,
	// without one). Only adapt sets it: a plain linked copy may share one.
	RefuseAccountInPiece bool
	// SourceContent is the source text ContentOverride was written from,
	// when the caller knows it. A linked copy then fails with
	// piece.ErrSourceChanged once the source no longer holds that text: the
	// override would adapt other text than the version the copy records.
	// Building the copy again can't help, since the override stays as it is.
	SourceContent *string
	// TitleOverride replaces the title when non-nil. When nil, the title
	// convention applies (unchanged same-platform; "<title> (Platform)"
	// cross-platform; unchanged when linking).
	TitleOverride *string
	// Link makes the copy an adaptation in the source's set (the set's when
	// the source is an adaptation itself), creating the set with the source
	// as original when it has none. Without it the copy is in no set.
	Link bool

	CopyMedia  bool
	CopyAssets bool
	CopyCTA    bool
	CopyPhase  bool
}

// DefaultOptions returns Options that copy everything (media, assets,
// CTA, phase) — the standard "duplicate this post" behaviour.
func DefaultOptions(actor, trigger string) Options {
	return Options{
		Actor:      actor,
		Trigger:    trigger,
		CopyMedia:  true,
		CopyAssets: true,
		CopyCTA:    true,
		CopyPhase:  true,
	}
}

// Result is the outcome of a clone.
type Result struct {
	// Post is the newly created draft.
	Post *models.Post
	// Adapted reports whether the cloned content differs from the source
	// (true when ContentOverride changed it).
	Adapted bool
	// PostTypeFellBack is true when a requested target post type was
	// invalid for the target platform and was replaced with the
	// platform default; the caller should tell the user.
	PostTypeFellBack bool
	// ResolvedPostType is the post type actually assigned to the clone.
	ResolvedPostType string
}

// Service performs clones. Construct with New.
type Service struct {
	db          *bun.DB
	posts       repository.PostRepository
	versions    repository.PostVersionRepository
	attachments repository.PostAttachmentRepository
	platforms   repository.PlatformRepository
	logs        repository.PostLogRepository
	store       storage.Storage
	hub         eventhub.Hub
	access      *platformaccess.Checker
	pieces      *piece.Service
}

// New wires a clone Service. store and hub may be nil (uploads /
// eventing disabled); logs may be nil (audit disabled).
// WithAccess refuses copies onto a platform the workspace can't use (disabled,
// or limited to other tenant groups). Without it every catalog platform is a
// valid target.
func (s *Service) WithAccess(access *platformaccess.Checker) *Service {
	s.access = access
	return s
}

// WithPieces enables linked copies (Options.Link); without it a linked clone
// is refused.
func (s *Service) WithPieces(pieces *piece.Service) *Service {
	s.pieces = pieces
	return s
}

func New(
	db *bun.DB,
	posts repository.PostRepository,
	versions repository.PostVersionRepository,
	attachments repository.PostAttachmentRepository,
	platforms repository.PlatformRepository,
	logs repository.PostLogRepository,
	store storage.Storage,
	hub eventhub.Hub,
) *Service {
	return &Service{
		db:          db,
		posts:       posts,
		versions:    versions,
		attachments: attachments,
		platforms:   platforms,
		logs:        logs,
		store:       store,
		hub:         hub,
	}
}

// target is the resolved platform and post type a clone lands on.
type target struct {
	platformID string
	platform   *models.Platform // nil for a platform-less draft
	postType   string
	fellBack   bool
}

// maxCloneAttempts bounds how often a linked copy is built again because its
// source changed while it was being copied.
const maxCloneAttempts = 3

// Clone duplicates the post identified by sourceID per opts and returns
// the new draft. The DB writes (post, attachment rows, v1 version,
// audit entry) commit in one transaction; storage copies happen before
// the transaction and are cleaned up if anything after them fails.
//
// A linked copy whose source changed before it joined the set is built
// again from the source as it is now; one that keeps changing fails with
// piece.ErrSourceChanged.
func (s *Service) Clone(ctx context.Context, sourceID string, opts Options) (*Result, error) {
	if opts.Link && s.pieces == nil {
		return nil, ErrLinkUnavailable
	}
	for range maxCloneAttempts - 1 {
		res, err := s.cloneOnce(ctx, sourceID, opts)
		if !errors.Is(err, piece.ErrSourceChanged) || opts.SourceContent != nil {
			return res, err
		}
	}
	return s.cloneOnce(ctx, sourceID, opts)
}

// cloneOnce is one attempt of Clone.
func (s *Service) cloneOnce(ctx context.Context, sourceID string, opts Options) (*Result, error) {
	src, err := s.posts.GetByID(ctx, sourceID)
	if err != nil {
		return nil, postaudit.NotFound(err, ErrSourceNotFound)
	}
	// The set checks the source under its lock against src; src must hold
	// the text the override was written from for that check to cover it.
	if opts.Link && opts.SourceContent != nil && *opts.SourceContent != src.Content {
		return nil, piece.ErrSourceChanged
	}
	tgt, err := s.resolveTarget(ctx, src, opts)
	if err != nil {
		return nil, err
	}

	content := src.Content
	if opts.ContentOverride != nil {
		content = *opts.ContentOverride
	}
	adapted := content != src.Content
	// A thread copied word for word keeps its breaks. A single post, or an
	// adapted body, copied into a thread is split here, with its media on
	// the first post; a retarget to a single-message type demotes the
	// clone.
	limit := update.ThreadLimitOf(tgt.platform)
	toThread := tgt.postType == models.PostTypeThread
	keepThread := toThread && src.IsThread() && !adapted
	if toThread && !keepThread {
		body, n, err := threadsplit.Body(content, limit)
		if err != nil {
			return nil, err
		}
		if n < 2 {
			// A thread of one post can't publish, so a body that fits one
			// post is copied as a single post, word for word, without a
			// divider line left around it, which a single post can't carry.
			tgt = singleTarget(src, tgt)
			content = threadsplit.JoinBody(content)
		} else {
			content = body
		}
	}

	newID, err := models.NewID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	clone := buildClone(src, tgt, opts, newID, content, limit, now)
	// Media stays on its posts only while they are the same posts: the
	// target's limit can split a thread without dividers differently, and a
	// post index would then point at other text, or at none.
	keepMediaPosts := keepThread && slices.Equal(clone.ThreadSegments, src.ThreadSegments)

	var copiedKeys []string
	committed := false
	defer func() {
		if !committed {
			s.cleanupKeys(context.Background(), copiedKeys)
		}
	}()

	// Blobs are copied before the transaction so the rows reference keys
	// that already exist.
	newAtts, copiedKeys, err := s.copyAttachments(ctx, src.ID, newID, opts, now, keepMediaPosts)
	if err != nil {
		return nil, err
	}
	versionID, err := models.NewID()
	if err != nil {
		return nil, err
	}
	version := &models.PostVersion{
		ID:            versionID,
		PostID:        newID,
		VersionNumber: 1,
		Content:       content,
		// Restoring the first version brings back the type the copy was
		// made as.
		PlatformPostType: tgt.postType,
		Note:             fmt.Sprintf("Cloned from #%s", src.ID),
		Creator:          postaudit.CreatorFor(opts.Trigger),
		CreatedBy:        opts.Actor,
	}
	logFor := func(pieceID string) (*models.PostLog, error) {
		return postaudit.NewLog(newID, models.PostLogEventPostCloned, opts.Actor, "post cloned from #"+src.ID, map[string]any{
			"source_post_id":  src.ID,
			"new_post_id":     newID,
			"target_platform": tgt.platformID,
			"adapted":         adapted,
			"trigger":         opts.Trigger,
			"linked":          opts.Link,
			"piece_id":        pieceID,
		})
	}
	// A planned post's theses are its brief; the copy needs them to be planned.
	thesesFrom := ""
	if src.Status == models.PostStatusPlanned {
		thesesFrom = src.ID
	}
	joined, err := s.insert(ctx, src, clone, newAtts, version, logFor, thesesFrom, opts)
	if err != nil {
		return nil, err
	}
	committed = true

	// Dotted bus wire type; the persisted post_logs / activity taxonomy
	// stays "post_cloned".
	postaudit.Publish(s.hub, newID, "post.cloned", opts.Actor, map[string]any{
		"sourcePostId": src.ID,
		"newPostId":    newID,
		"adapted":      adapted,
	})
	s.publishLinked(joined, opts.Actor)

	return &Result{
		Post:             clone,
		Adapted:          adapted,
		PostTypeFellBack: tgt.fellBack,
		ResolvedPostType: tgt.postType,
	}, nil
}

// publishLinked tells the posts of the set a linked copy joined that the set
// changed, so an open one redraws its list of the set's posts. joined is nil
// for a copy in no set.
func (s *Service) publishLinked(joined *piece.Joined, actor string) {
	if joined == nil {
		return
	}
	for _, id := range joined.Notify {
		postaudit.Publish(s.hub, id, "post.piece_changed", actor, map[string]any{
			"pieceId": joined.PieceID,
			"change":  "linked",
		})
	}
}

// resolveTarget picks the clone's platform and post type. An unknown
// platform or one without post types yields ErrInvalidPlatform; a
// requested post type the platform lacks falls back to its default.
func (s *Service) resolveTarget(ctx context.Context, src *models.Post, opts Options) (target, error) {
	tgt := target{platformID: cmp.Or(opts.TargetPlatformID, src.PlatformID)}
	if tgt.platformID == "" {
		return tgt, nil
	}
	p, err := s.platforms.GetByID(ctx, tgt.platformID)
	if err != nil {
		return target{}, postaudit.NotFound(err, fmt.Errorf("%w: %s", ErrInvalidPlatform, tgt.platformID))
	}
	// A copy may move onto another platform only if the workspace can use it.
	if tgt.platformID != src.PlatformID && s.access != nil {
		ok, err := s.access.Visible(ctx, p)
		if err != nil {
			return target{}, err
		}
		if !ok {
			return target{}, fmt.Errorf("%w: %s", ErrInvalidPlatform, tgt.platformID)
		}
	}
	tgt.platform = p
	tgt.postType = cmp.Or(opts.TargetPostType, src.PlatformPostType)
	if _, ok := p.PostTypes[tgt.postType]; tgt.postType != "" && ok {
		return tgt, nil
	}
	def := defaultPostType(p.PostTypes)
	if def == "" {
		return target{}, fmt.Errorf("%w: %s has no post types", ErrInvalidPlatform, tgt.platformID)
	}
	// Only a requested (non-empty) type that didn't fit is worth reporting.
	tgt.fellBack = tgt.postType != "" && tgt.postType != def
	tgt.postType = def
	return tgt, nil
}

// singleTarget is tgt with a single-post type in place of a thread: the
// source's own type when the platform takes it, else the platform's default.
// It is reported as a fallback, so the caller can say the copy isn't a thread.
func singleTarget(src *models.Post, tgt target) target {
	tgt.fellBack = true
	if _, ok := tgt.platform.PostTypes[src.PlatformPostType]; ok && src.PlatformPostType != models.PostTypeThread {
		tgt.postType = src.PlatformPostType
		return tgt
	}
	types := maps.Clone(tgt.platform.PostTypes)
	delete(types, models.PostTypeThread)
	tgt.postType = defaultPostType(types)
	return tgt
}

// buildClone assembles the new draft row from src per opts; a thread's
// posts are split out of content with the target's limit.
func buildClone(src *models.Post, tgt target, opts Options, newID, content string, limit int, now time.Time) *models.Post {
	title := cloneTitle(src, tgt, opts)

	clone := &models.Post{
		ID:               newID,
		CampaignID:       src.CampaignID,
		PlatformID:       tgt.platformID,
		PlatformPostType: tgt.postType,
		Title:            title,
		Content:          content,
		// The body is copied, so its shape is too — even across platforms.
		ContentFormat: src.ContentFormat,
		// So is its language, until Post quality reads the copy again.
		Language: src.Language,
		// Same campaign, so the series stays in scope.
		SeriesID:  src.SeriesID,
		MediaURLs: models.StringSlice{},
		// A copy of a planned post stays planned until it has a body.
		Status:           cloneStatus(src.Status, content),
		CTAType:          models.CTATypeNone,
		UsedAssetIDs:     models.StringSlice{},
		ClonedFromPostID: &src.ID,
		CreatedBy:        opts.Actor,
		CreatedAt:        now,
		UpdatedAt:        now,
		UsedAssets:       []models.Asset{},
	}
	// The copy is the source's, or an adaptation of it for another
	// platform, so it keeps the source's grounding either way.
	if src.GroundingMode != nil {
		clone.GroundingMode = new(*src.GroundingMode)
	}
	update.ApplyThreadSegments(clone, limit)
	// A first comment is written for its platform; one carried to another
	// platform could be unsupported there and would block publishing.
	if tgt.platformID == src.PlatformID {
		clone.FirstComment = src.FirstComment
		clone.FirstCommentDelayMinutes = src.FirstCommentDelayMinutes
		// The network switches and a pin's board, cover and label carry over
		// too, but a forum topic and a board belong to the source's account.
		clone.PlatformOptions = src.PlatformOptions.ForAnotherAccount()
		if opts.TargetSocialAccountID == "" || opts.TargetSocialAccountID == src.SocialAccountID {
			clone.PlatformOptions = src.PlatformOptions.Clone()
		}
	}
	clone.SocialAccountID = opts.TargetSocialAccountID
	clone.ScheduledAt = opts.ScheduledAt
	if opts.CopyMedia {
		clone.MediaURLs = append(models.StringSlice{}, src.MediaURLs...)
	}
	if opts.CopyAssets {
		clone.UsedAssetIDs = append(models.StringSlice{}, src.UsedAssetIDs...)
	}
	if opts.CopyCTA {
		clone.CTAType = src.CTAType
		clone.CTAUrl = src.CTAUrl
		clone.TargetAudienceNotes = src.TargetAudienceNotes
	}
	// A network with a destination link field gets the campaign's default
	// link when the source has none.
	if clone.CTAUrl == "" && tgt.platform != nil && tgt.platform.TextConstraints.DestinationLink {
		if link := src.Campaign.PlatformOptions(tgt.platformID).DefaultLink; link != "" {
			clone.CTAUrl = link
			clone.CTAType = models.CTATypeFor(link)
		}
	}
	if opts.CopyPhase {
		clone.CampaignTypePhaseID = src.CampaignTypePhaseID
	}
	return clone
}

// cloneTitle is the copy's title. A copy for another platform is marked with
// that platform's name, unless it is linked (its set shows the platform) or
// the platform publishes the title (Pinterest's pin title): there the
// source's title is kept, cut to the platform's limit.
func cloneTitle(src *models.Post, tgt target, opts Options) string {
	switch {
	case opts.TitleOverride != nil:
		return *opts.TitleOverride
	case tgt.platform == nil || tgt.platformID == src.PlatformID:
		return src.Title
	case tgt.platform.TextConstraints.RequiresTitle:
		return truncateRunes(strings.TrimSpace(src.Title), tgt.platform.TextConstraints.MaxTitleChars)
	case opts.Link:
		return src.Title
	default:
		return src.Title + " (" + tgt.platform.Name + ")"
	}
}

// truncateRunes cuts s to at most n runes (n <= 0 keeps it whole), at a word
// boundary when one is close.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if n <= 0 || len(r) <= n {
		return s
	}
	cut := string(r[:n])
	if i := strings.LastIndexByte(cut, ' '); i > len(cut)*3/4 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut)
}

// insert writes the clone, its attachments, its v1 version, the
// draft_thesis notes of post thesesFrom (none when "") and the audit entry
// from logFor in one transaction. A linked clone first joins its source's set,
// which insert returns (nil when not linked).
func (s *Service) insert(
	ctx context.Context,
	src *models.Post,
	clone *models.Post,
	atts []*models.PostAttachment,
	version *models.PostVersion,
	logFor func(pieceID string) (*models.PostLog, error),
	thesesFrom string,
	opts Options,
) (*piece.Joined, error) {
	var joined *piece.Joined
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		pieceID := ""
		if opts.Link {
			join := piece.JoinOptions{VersionID: opts.AdaptedFromVersionID}
			if opts.RefuseAccountInPiece {
				join.RefuseAccount = piece.AccountKey(clone.SocialAccountID, clone.PlatformID)
			}
			j, err := s.pieces.JoinForClone(ctx, tx, src, opts.Actor, join)
			if err != nil {
				return err
			}
			joined, pieceID = j, j.PieceID
			clone.PieceID, clone.AdaptedFromVersionID = &j.PieceID, &j.VersionID
		}
		if _, err := tx.NewInsert().Model(clone).Exec(ctx); err != nil {
			return err
		}
		if thesesFrom != "" {
			if err := copyTheses(ctx, tx, thesesFrom, clone); err != nil {
				return err
			}
		}
		for _, a := range atts {
			if _, err := tx.NewInsert().Model(a).Exec(ctx); err != nil {
				return err
			}
		}
		if _, err := tx.NewInsert().Model(version).Exec(ctx); err != nil {
			return err
		}
		if err := copyIdeaLinks(ctx, tx, clone); err != nil {
			return err
		}
		if s.logs == nil {
			return nil
		}
		logEntry, err := logFor(pieceID)
		if err != nil {
			return err
		}
		return s.logs.AppendTx(ctx, tx, logEntry)
	})
	if errors.Is(err, piece.ErrPostNotFound) {
		// Deleted while the copy was being built.
		return nil, ErrSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	return joined, nil
}

// copyTheses copies post srcID's draft_thesis notes onto clone, keeping
// their author, origin and order: notes are read oldest first, so each copy
// is stamped a microsecond after the one before it.
func copyTheses(ctx context.Context, tx bun.Tx, srcID string, clone *models.Post) error {
	var notes []models.PostNote
	if err := tx.NewSelect().Model(&notes).
		Where("pn.post_id = ? AND pn.type = ?", srcID, models.PostNoteTypeDraftThesis).
		OrderExpr("pn.created_at, pn.id").
		Scan(ctx); err != nil {
		return err
	}
	if len(notes) == 0 {
		return nil
	}
	for i := range notes {
		id, err := models.NewID()
		if err != nil {
			return err
		}
		notes[i].ID, notes[i].PostID = id, clone.ID
		at := clone.CreatedAt.Add(time.Duration(i) * time.Microsecond)
		notes[i].CreatedAt, notes[i].UpdatedAt = at, at
	}
	_, err := tx.NewInsert().Model(&notes).Exec(ctx)
	return err
}

// copyAttachments duplicates the source post's attachments to newPostID,
// copying each blob (and thumbnail) to a fresh key. Returns the new
// rows (to be inserted in the caller's transaction) and the keys
// written, which the caller deletes if a later step fails.
func (s *Service) copyAttachments(
	ctx context.Context,
	srcPostID,
	newPostID string,
	opts Options,
	now time.Time,
	keepMediaPosts bool,
) ([]*models.PostAttachment, []string, error) {
	if !opts.CopyMedia {
		return nil, nil, nil
	}
	srcAtts, err := s.attachments.ListByPostID(ctx, srcPostID)
	if err != nil {
		return nil, nil, err
	}
	// Refuse rather than write rows that reference never-copied objects.
	if s.store == nil && slices.ContainsFunc(srcAtts, hasBlob) {
		return nil, nil, ErrStorageUnavailable
	}

	var newAtts []*models.PostAttachment
	var copiedKeys []string
	for i, a := range srcAtts {
		attID, err := models.NewID()
		if err != nil {
			return nil, copiedKeys, err
		}
		prefix := "post-attachments/" + newPostID + "/" + attID
		newKey := storage.TenantKey(ctx, prefix+path.Ext(a.S3Key))
		if err := s.copyBlob(ctx, a.S3Key, newKey, &copiedKeys); err != nil {
			return nil, copiedKeys, err
		}
		var newThumb string
		if a.ThumbnailS3Key != "" {
			newThumb = storage.TenantKey(ctx, prefix+".thumb.png")
			if err := s.copyBlob(ctx, a.ThumbnailS3Key, newThumb, &copiedKeys); err != nil {
				return nil, copiedKeys, err
			}
		}

		// Media keeps its post only when the clone has the same posts.
		var segIdx *int
		if keepMediaPosts {
			segIdx = a.SegmentIndex
		}
		newAtts = append(newAtts, &models.PostAttachment{
			ID:             attID,
			PostID:         newPostID,
			Position:       i,
			SegmentIndex:   segIdx,
			MimeType:       a.MimeType,
			SizeBytes:      a.SizeBytes,
			Width:          a.Width,
			Height:         a.Height,
			IsAnimated:     a.IsAnimated,
			PageCount:      a.PageCount,
			ChecksumSHA256: a.ChecksumSHA256,
			S3Key:          newKey,
			ThumbnailS3Key: newThumb,
			CreatedBy:      opts.Actor,
			CreatedAt:      now,
		})
	}
	return newAtts, copiedKeys, nil
}

func hasBlob(a models.PostAttachment) bool {
	return a.S3Key != "" || a.ThumbnailS3Key != ""
}

// copyBlob copies srcKey to dstKey and records dstKey in copied. It is a
// no-op when storage is disabled or srcKey is empty.
func (s *Service) copyBlob(ctx context.Context, srcKey, dstKey string, copied *[]string) error {
	if s.store == nil || srcKey == "" {
		return nil
	}
	if err := s.store.Copy(ctx, srcKey, dstKey); err != nil {
		return err
	}
	*copied = append(*copied, dstKey)
	return nil
}

func (s *Service) cleanupKeys(ctx context.Context, keys []string) {
	if s.store == nil {
		return
	}
	for _, k := range keys {
		_ = s.store.Delete(ctx, k)
	}
}

// defaultPostType picks a platform's default post type, preferring
// "text-post" and otherwise the lexicographically first slug.
func defaultPostType(types models.PostTypeMap) string {
	if _, ok := types["text-post"]; ok {
		return "text-post"
	}
	if len(types) == 0 {
		return ""
	}
	return slices.Min(slices.Collect(maps.Keys(types)))
}

// cloneStatus is a copy's status: planned for a planned source whose body
// is still empty, a draft otherwise.
func cloneStatus(src models.PostStatus, content string) models.PostStatus {
	if src == models.PostStatusPlanned {
		return src.WithBody(content)
	}
	return models.PostStatusDraft
}
