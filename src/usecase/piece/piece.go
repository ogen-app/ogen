// Package piece keeps sets: an original post and the posts adapted from it
// for other platforms or accounts, in one campaign. On screen a set has no
// noun; in code it is a piece.
//
// Every write that changes a set's members or its original takes one lock
// order: the set row first, then the post rows, in id order. A post in no set
// is locked directly. Having locked, the write reads the post's set again and
// starts over when it changed meanwhile.
package piece

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// ErrPostNotFound is returned when the post doesn't exist in this tenant.
var ErrPostNotFound = errors.New("post not found")

// ErrNotInPiece is returned when the post is in no set.
var ErrNotInPiece = errors.New("post is not in a set")

// ErrAccountInPiece is returned when a copy that may not share an account
// with its set would.
var ErrAccountInPiece = errors.New("the account already has a post in the set")

// ErrSourceChanged is returned when the post a copy was built from changed
// (its text, link, type or campaign) before the copy could join its set. The
// copy would hold other text, or sit in another campaign, than the set
// records; the caller builds it again.
var ErrSourceChanged = errors.New("the post changed while it was being copied")

// errPieceChanged reports that a post's set changed between reading it and
// locking it.
var errPieceChanged = errors.New("post's set changed while it was being locked")

// maxLockAttempts bounds how often a write starts over when the set it
// locked changed meanwhile.
const maxLockAttempts = 3

// RebaseFunc brings every member of a set in step with its original's current
// text, inside the caller's transaction: each member records the original's
// current version, and the original records none. A change of original runs
// it, so nothing is behind right after.
type RebaseFunc func(ctx context.Context, tx bun.Tx, pieceID, actor string) error

// MoveDateFunc moves post's date to to, by the rules of a single post's date
// change, writing only the date, on db.
type MoveDateFunc func(ctx context.Context, db bun.IDB, post *models.Post, to time.Time, actor string) error

// Service reads and changes sets. Construct with New.
type Service struct {
	db       *bun.DB
	posts    repository.PostRepository
	pieces   repository.PieceRepository
	logs     repository.PostLogRepository
	hub      eventhub.Hub
	rebase   RebaseFunc
	moveDate MoveDateFunc
}

// New wires a Service. A change of original rebases with RebaseToOriginal
// until WithRebase replaces it.
func New(db *bun.DB, posts repository.PostRepository, pieces repository.PieceRepository) *Service {
	return &Service{db: db, posts: posts, pieces: pieces, rebase: RebaseToOriginal}
}

// WithEvents records the set's writes in the posts' logs and tells open posts
// through hub. Either may be nil.
func (s *Service) WithEvents(logs repository.PostLogRepository, hub eventhub.Hub) *Service {
	s.logs, s.hub = logs, hub
	return s
}

// WithRebase replaces how a change of original brings the members in step.
func (s *Service) WithRebase(rebase RebaseFunc) *Service {
	s.rebase = rebase
	return s
}

// WithMoveDate enables Shift, which moves each member's date through move.
func (s *Service) WithMoveDate(move MoveDateFunc) *Service {
	s.moveDate = move
	return s
}

// Get returns the set postID is in and its members' ids in member order.
func (s *Service) Get(ctx context.Context, postID string) (*models.ContentPiece, []string, error) {
	post, err := s.posts.GetRowByID(ctx, postID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrPostNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	if post.PieceID == nil {
		return nil, nil, ErrNotInPiece
	}
	ids, err := s.pieces.MemberIDs(ctx, *post.PieceID)
	if err != nil {
		return nil, nil, err
	}
	if !slices.Contains(ids, postID) {
		return nil, nil, ErrNotInPiece
	}
	piece, err := s.pieces.GetByID(ctx, *post.PieceID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotInPiece
	}
	if err != nil {
		return nil, nil, err
	}
	return piece, ids, nil
}

// JoinOptions shape how a linked copy joins its set.
type JoinOptions struct {
	// RefuseAccount, when set, fails the join with ErrAccountInPiece when a
	// post of the set already goes out through it (see AccountKey).
	RefuseAccount string
	// VersionID is the version of the original the copy is made from, when
	// the caller has snapshotted it already; empty snapshots it here.
	VersionID string
}

// AccountKey is what a set is keyed by for a post: its account, or its
// platform when it names none.
func AccountKey(socialAccountID, platformID string) string {
	if socialAccountID != "" {
		return "account:" + socialAccountID
	}
	return "platform:" + platformID
}

// Joined is the set a linked copy joins.
type Joined struct {
	PieceID string
	// VersionID is the version of the set's original the copy is made from
	// (see Snapshot).
	VersionID string
	// Notify are the posts to tell that the set changed: the source, the
	// original and every member before the copy.
	Notify []string
}

// JoinForClone readies the set a linked copy of source joins, on the clone's
// transaction tx, before the copy is inserted. source is the post as the copy
// was built from it; when the locked row differs, JoinForClone fails with
// ErrSourceChanged.
//
// A source in a set brings the copy into that set, its original staying the
// original even when the source is an adaptation. A source in no set becomes
// the original of a new one.
func (s *Service) JoinForClone(ctx context.Context, tx bun.Tx, built *models.Post, actor string, opts JoinOptions) (*Joined, error) {
	set, err := lockSet(ctx, tx, built.ID, nil)
	if err != nil {
		return nil, err
	}
	source := set.post
	if source.Content != built.Content || source.CTAUrl != built.CTAUrl ||
		source.PlatformPostType != built.PlatformPostType || source.CampaignID != built.CampaignID {
		return nil, ErrSourceChanged
	}
	if opts.RefuseAccount != "" {
		// The set's posts, or the source alone before it has a set.
		members := set.members
		if set.piece == nil {
			members = []models.Post{*source}
		}
		if slices.ContainsFunc(members, func(m models.Post) bool {
			return AccountKey(m.SocialAccountID, m.PlatformID) == opts.RefuseAccount
		}) {
			return nil, ErrAccountInPiece
		}
	}
	piece := set.piece
	if piece == nil {
		piece, err = ensure(ctx, tx, source)
	} else {
		err = touch(ctx, tx, piece.ID)
	}
	if err != nil {
		return nil, err
	}
	versionID := opts.VersionID
	if versionID == "" {
		if versionID, err = Snapshot(ctx, tx, piece.OriginalPostID, actor); err != nil {
			return nil, err
		}
	}
	notify := append(memberIDs(set.members), source.ID, piece.OriginalPostID)
	slices.Sort(notify)
	return &Joined{PieceID: piece.ID, VersionID: versionID, Notify: slices.Compact(notify)}, nil
}

// ErrNotOriginal is returned by EnsureSnapshot for a post that is an
// adaptation in its set.
var ErrNotOriginal = errors.New("the post is an adaptation, not its set's original")

// Snapshotted is the set copies are about to join and the version of its
// original they are made from.
type Snapshotted struct {
	PieceID   string
	VersionID string
	// Content is the original's text the version holds.
	Content string
	// Created reports that the set was made for these copies.
	Created bool
}

// EnsureSnapshot makes originalID the original of a new set when it is in
// none, and returns its set and a version holding its current text (see
// Snapshot), for copies about to be made from it.
func (s *Service) EnsureSnapshot(ctx context.Context, originalID, actor string) (*Snapshotted, error) {
	out := &Snapshotted{}
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		set, err := lockSet(ctx, tx, originalID, nil)
		if err != nil {
			return err
		}
		piece := set.piece
		switch {
		case piece == nil:
			if piece, err = ensure(ctx, tx, set.post); err != nil {
				return err
			}
			out.Created = true
		case piece.OriginalPostID != originalID:
			return ErrNotOriginal
		}
		out.PieceID, out.Content = piece.ID, set.post.Content
		out.VersionID, err = Snapshot(ctx, tx, originalID, actor)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DissolveIfAlone deletes set pieceID when it holds fewer than two posts,
// taking its post out of it: what is left when no copy joined a set made
// for copies.
func (s *Service) DissolveIfAlone(ctx context.Context, pieceID, actor string) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, members, err := lockPiece(ctx, tx, pieceID)
		if errors.Is(err, ErrPieceNotFound) || err == nil && len(members) >= 2 {
			return nil
		}
		if err != nil {
			return err
		}
		return s.dissolve(ctx, tx, pieceID, memberIDs(members), actor)
	})
}

// Snapshot returns a version of post originalID holding its current text:
// its latest version when that holds it, else a new system version saved for
// the purpose. Plain saves add no version, so the latest version can be
// behind the post. Every adaptation records the version it was made from
// through it. The caller's transaction tx locks the post's row (again).
func Snapshot(ctx context.Context, tx bun.Tx, originalID, actor string) (string, error) {
	var post models.Post
	err := tx.NewSelect().Model(&post).
		Column("po.id", "po.content").
		Where("po.id = ?", originalID).
		For("UPDATE").
		Scan(ctx)
	if err != nil {
		return "", fmt.Errorf("lock the original: %w", err)
	}
	var latest models.PostVersion
	err = tx.NewSelect().Model(&latest).
		Column("pv.id", "pv.version_number", "pv.content").
		Where("pv.post_id = ?", originalID).
		OrderExpr("pv.version_number DESC").
		Limit(1).
		Scan(ctx)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", fmt.Errorf("read the original's latest version: %w", err)
	case latest.Content == post.Content:
		// The exact text: a submit snapshot that appended a link post's URL
		// holds other text, and would read as behind.
		return latest.ID, nil
	}
	id, err := models.NewID()
	if err != nil {
		return "", err
	}
	_, err = tx.NewInsert().Model(&models.PostVersion{
		ID:            id,
		PostID:        originalID,
		VersionNumber: latest.VersionNumber + 1,
		Content:       post.Content,
		Note:          models.PostVersionNoteAdaptationBase,
		Creator:       models.PostVersionCreatorSystem,
		CreatedBy:     actor,
	}).Exec(ctx)
	if err != nil {
		return "", fmt.Errorf("snapshot the original: %w", err)
	}
	return id, nil
}

// RebaseToOriginal is the RebaseFunc that records, for every member but the
// original, a version holding the original's current text (Snapshot).
func RebaseToOriginal(ctx context.Context, tx bun.Tx, pieceID, actor string) error {
	var originalID string
	if err := tx.NewSelect().Model((*models.ContentPiece)(nil)).
		Column("pc.original_post_id").
		Where("pc.id = ?", pieceID).
		Scan(ctx, &originalID); err != nil {
		return fmt.Errorf("read the set's original: %w", err)
	}
	versionID, err := Snapshot(ctx, tx, originalID, actor)
	if err != nil {
		return err
	}
	if _, err := tx.NewUpdate().Model((*models.Post)(nil)).
		Set("adapted_from_version_id = CASE WHEN po.id = ? THEN NULL ELSE ? END", originalID, versionID).
		Where("po.piece_id = ?", pieceID).
		Exec(ctx); err != nil {
		return fmt.Errorf("bring the set's posts in step: %w", err)
	}
	return nil
}

// Locked is a post locked for a write about its set, with its set and the
// set's posts locked before it.
type Locked struct {
	// Piece is the post's set; nil when it is in none.
	Piece *models.ContentPiece
	Post  *models.Post
	// Members are the set's posts in member order; nil without a set.
	Members []models.Post
}

// LockPost takes the set's lock order for a write about postID in tx: its
// set's row, then the set's posts and postID, in id order. A missing post
// fails with ErrPostNotFound.
func LockPost(ctx context.Context, tx bun.Tx, postID string) (*Locked, error) {
	set, err := lockSet(ctx, tx, postID, nil)
	if err != nil {
		return nil, err
	}
	return &Locked{Piece: set.piece, Post: set.post, Members: set.members}, nil
}

// lockedSet is what a write locked: the post it is about, its set and the
// set's posts, and the other posts it changes.
type lockedSet struct {
	// piece is the post's set; nil when it is in none.
	piece *models.ContentPiece
	post  *models.Post
	// members are the set's posts in member order: scheduled first by date,
	// then unscheduled, each by creation. Nil without a set.
	members []models.Post
	// others are the other posts asked for, by id; a missing one doesn't
	// exist in this tenant.
	others map[string]*models.Post
}

// lockSet takes the lock order for a write about postID: its set's row, then
// the set's posts, postID and others, in id order. A missing postID fails
// with ErrPostNotFound.
func lockSet(ctx context.Context, tx bun.Tx, postID string, others []string) (*lockedSet, error) {
	for range maxLockAttempts {
		var set *lockedSet
		// A savepoint, so starting over lets go of the rows locked so far.
		err := tx.RunInTx(ctx, nil, func(ctx context.Context, sp bun.Tx) error {
			var err error
			set, err = lockOnce(ctx, sp, postID, others)
			return err
		})
		if errors.Is(err, errPieceChanged) {
			continue
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrPostNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("lock the post's set: %w", err)
		}
		return set, nil
	}
	return nil, fmt.Errorf("lock the post's set: %w", errPieceChanged)
}

// lockOnce is one attempt of lockSet. It fails with errPieceChanged when the
// post's set changed between reading it and locking it.
func lockOnce(ctx context.Context, sp bun.Tx, postID string, others []string) (*lockedSet, error) {
	var seen models.Post
	if err := sp.NewSelect().Model(&seen).Column("po.id", "po.piece_id").Where("po.id = ?", postID).Scan(ctx); err != nil {
		return nil, err
	}
	set := &lockedSet{others: map[string]*models.Post{}}
	ids := append([]string{postID}, others...)
	if seen.PieceID != nil {
		set.piece = new(models.ContentPiece)
		err := sp.NewSelect().Model(set.piece).Where("pc.id = ?", *seen.PieceID).For("UPDATE").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errPieceChanged
		}
		if err != nil {
			return nil, err
		}
		// With the set locked its posts can't change, so they can be read
		// before they are locked.
		var memberIDs []string
		if err := sp.NewSelect().Model((*models.Post)(nil)).Column("po.id").
			Where("po.piece_id = ?", set.piece.ID).Scan(ctx, &memberIDs); err != nil {
			return nil, err
		}
		ids = append(ids, memberIDs...)
	}
	slices.Sort(ids)
	var rows []models.Post
	if err := sp.NewSelect().Model(&rows).
		Where("po.id IN (?)", bun.List(slices.Compact(ids))).
		OrderExpr("po.id").
		For("UPDATE").
		Scan(ctx); err != nil {
		return nil, err
	}
	for i := range rows {
		row := &rows[i]
		switch {
		case row.ID == postID:
			set.post = row
		case slices.Contains(others, row.ID):
			set.others[row.ID] = row
		}
		if set.piece != nil && row.PieceID != nil && *row.PieceID == set.piece.ID {
			set.members = append(set.members, *row)
		}
	}
	if set.post == nil {
		return nil, sql.ErrNoRows
	}
	if !samePiece(set.post.PieceID, seen.PieceID) {
		return nil, errPieceChanged
	}
	slices.SortFunc(set.members, memberOrder)
	return set, nil
}

// memberOrder is the set's order: scheduled first by date, then unscheduled,
// each by creation, then id. The first is who becomes the original when the
// original leaves.
func memberOrder(a, b models.Post) int {
	switch {
	case a.ScheduledAt != nil && b.ScheduledAt == nil:
		return -1
	case a.ScheduledAt == nil && b.ScheduledAt != nil:
		return 1
	case a.ScheduledAt != nil:
		if c := a.ScheduledAt.Compare(*b.ScheduledAt); c != 0 {
			return c
		}
	}
	return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
}

func memberIDs(members []models.Post) []string {
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.ID
	}
	return ids
}

func samePiece(a, b *string) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

// ensure makes post, locked, the original of a new set in its campaign. The
// set's idea is the post's first.
func ensure(ctx context.Context, tx bun.Tx, post *models.Post) (*models.ContentPiece, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	piece := &models.ContentPiece{ID: id, CampaignID: post.CampaignID, OriginalPostID: post.ID}
	if piece.IdeaID, err = firstIdea(ctx, tx, post.ID); err != nil {
		return nil, err
	}
	if _, err := tx.NewInsert().Model(piece).Exec(ctx); err != nil {
		return nil, fmt.Errorf("create the set: %w", err)
	}
	if _, err := tx.NewUpdate().Model((*models.Post)(nil)).
		Set("piece_id = ?", piece.ID).
		Where("po.id = ?", post.ID).
		Exec(ctx); err != nil {
		return nil, fmt.Errorf("make the post the set's original: %w", err)
	}
	post.PieceID = &piece.ID
	return piece, nil
}

// firstIdea is the first idea post was made from; nil when none.
func firstIdea(ctx context.Context, tx bun.Tx, postID string) (*string, error) {
	var ideaIDs []string
	if err := tx.NewSelect().Model((*models.PostIdea)(nil)).
		Column("pi.idea_id").
		Where("pi.post_id = ?", postID).
		OrderExpr("pi.position, pi.idea_id").
		Limit(1).
		Scan(ctx, &ideaIDs); err != nil {
		return nil, fmt.Errorf("read the original's idea: %w", err)
	}
	if len(ideaIDs) == 0 {
		return nil, nil
	}
	return &ideaIDs[0], nil
}

// touch marks the set changed.
func touch(ctx context.Context, tx bun.Tx, pieceID string) error {
	_, err := tx.NewUpdate().Model((*models.ContentPiece)(nil)).
		Set("updated_at = ?", time.Now().UTC()).
		Where("pc.id = ?", pieceID).
		Exec(ctx)
	return err
}
