// Package piece keeps sets: an original post and the posts adapted from it
// for other platforms or accounts, in one campaign. On screen a set has no
// noun; in code it is a piece.
//
// Every write that changes a set's members takes one lock order: the set row
// first, then the post rows it changes, in id order. A post in no set is
// locked directly. Having locked, the write reads the post's set again and
// starts over when it changed meanwhile.
package piece

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// ErrPostNotFound is returned when the post doesn't exist in this tenant.
var ErrPostNotFound = errors.New("post not found")

// ErrNotInPiece is returned when the post is in no set, or its set doesn't
// show (see repository.PieceRepository.MemberIDs).
var ErrNotInPiece = errors.New("post is not in a set")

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

// Service reads and changes sets. Construct with New.
type Service struct {
	db     *bun.DB
	posts  repository.PostRepository
	pieces repository.PieceRepository
}

// New wires a Service.
func New(db *bun.DB, posts repository.PostRepository, pieces repository.PieceRepository) *Service {
	return &Service{db: db, posts: posts, pieces: pieces}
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
// the original of a new one. A source whose set lives in another campaign
// (it moved there) is treated as in none, unless it is that set's original:
// the set then follows it to its campaign.
func (s *Service) JoinForClone(ctx context.Context, tx bun.Tx, built *models.Post, actor string) (*Joined, error) {
	sourceID := built.ID
	piece, source, err := lockPost(ctx, tx, sourceID)
	if err != nil {
		return nil, err
	}
	if source.Content != built.Content || source.CTAUrl != built.CTAUrl ||
		source.PlatformPostType != built.PlatformPostType || source.CampaignID != built.CampaignID {
		return nil, ErrSourceChanged
	}
	switch {
	case piece == nil:
		piece, err = ensure(ctx, tx, source)
	case piece.CampaignID != source.CampaignID && piece.OriginalPostID == source.ID:
		err = moveToCampaign(ctx, tx, piece, source.CampaignID)
	case piece.CampaignID != source.CampaignID:
		piece, err = ensure(ctx, tx, source)
	default:
		err = touch(ctx, tx, piece.ID)
	}
	if err != nil {
		return nil, err
	}
	versionID, err := Snapshot(ctx, tx, piece.OriginalPostID, actor)
	if err != nil {
		return nil, err
	}
	var members []string
	if err := tx.NewSelect().Model((*models.Post)(nil)).
		Column("po.id").
		Where("po.piece_id = ?", piece.ID).
		Scan(ctx, &members); err != nil {
		return nil, fmt.Errorf("read the set's members: %w", err)
	}
	notify := append([]string{sourceID, piece.OriginalPostID}, members...)
	slices.Sort(notify)
	return &Joined{PieceID: piece.ID, VersionID: versionID, Notify: slices.Compact(notify)}, nil
}

// Snapshot returns a version of post originalID holding its current text:
// its latest version when that holds it, else a new system version saved for
// the purpose. Plain saves add no version, so the latest version can be
// behind the post. Every adaptation records the version it was made from
// through it. The caller's transaction tx locks the post's row (again).
func Snapshot(ctx context.Context, tx bun.Tx, originalID, actor string) (string, error) {
	var post models.Post
	err := tx.NewSelect().Model(&post).
		Column("po.id", "po.content", "po.cta_url", "po.platform_post_type").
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
	case latest.Content == post.Content || latest.Content == post.SnapshotContent():
		// A submit or publish snapshot holds the link a link post went out
		// with; it is the same text.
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

// lockPost takes the lock order for a write that changes the set of postID:
// its set's row, then the post and the set's original in id order. It
// returns the set (nil when the post is in none) and the post as locked.
func lockPost(ctx context.Context, tx bun.Tx, postID string) (*models.ContentPiece, *models.Post, error) {
	for range maxLockAttempts {
		var piece *models.ContentPiece
		var post *models.Post
		// A savepoint, so starting over lets go of the rows locked so far.
		err := tx.RunInTx(ctx, nil, func(ctx context.Context, sp bun.Tx) error {
			var err error
			piece, post, err = lockOnce(ctx, sp, postID)
			return err
		})
		if errors.Is(err, errPieceChanged) {
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("lock the post's set: %w", err)
		}
		return piece, post, nil
	}
	return nil, nil, fmt.Errorf("lock the post's set: %w", errPieceChanged)
}

// lockOnce is one attempt of lockPost. It fails with errPieceChanged when the
// post's set changed between reading it and locking it.
func lockOnce(ctx context.Context, sp bun.Tx, postID string) (*models.ContentPiece, *models.Post, error) {
	var seen models.Post
	if err := sp.NewSelect().Model(&seen).Column("po.id", "po.piece_id").Where("po.id = ?", postID).Scan(ctx); err != nil {
		return nil, nil, err
	}
	var piece *models.ContentPiece
	ids := []string{postID}
	if seen.PieceID != nil {
		piece = new(models.ContentPiece)
		err := sp.NewSelect().Model(piece).Where("pc.id = ?", *seen.PieceID).For("UPDATE").Scan(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, errPieceChanged
		}
		if err != nil {
			return nil, nil, err
		}
		if piece.OriginalPostID != postID {
			ids = append(ids, piece.OriginalPostID)
		}
	}
	var rows []models.Post
	if err := sp.NewSelect().Model(&rows).
		Column("po.id", "po.campaign_id", "po.piece_id", "po.content", "po.cta_url", "po.platform_post_type").
		Where("po.id IN (?)", bun.List(ids)).
		OrderExpr("po.id").
		For("UPDATE").
		Scan(ctx); err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(rows, func(p models.Post) bool { return p.ID == postID })
	if i < 0 {
		return nil, nil, sql.ErrNoRows
	}
	if !samePiece(rows[i].PieceID, seen.PieceID) {
		return nil, nil, errPieceChanged
	}
	return piece, &rows[i], nil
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
	var ideaIDs []string
	if err := tx.NewSelect().Model((*models.PostIdea)(nil)).
		Column("pi.idea_id").
		Where("pi.post_id = ?", post.ID).
		OrderExpr("pi.position, pi.idea_id").
		Limit(1).
		Scan(ctx, &ideaIDs); err != nil {
		return nil, fmt.Errorf("read the original's idea: %w", err)
	}
	if len(ideaIDs) > 0 {
		piece.IdeaID = &ideaIDs[0]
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

// moveToCampaign moves the set to campaignID, where its original now is.
func moveToCampaign(ctx context.Context, tx bun.Tx, piece *models.ContentPiece, campaignID string) error {
	piece.CampaignID = campaignID
	_, err := tx.NewUpdate().Model((*models.ContentPiece)(nil)).
		Set("campaign_id = ?", campaignID).
		Set("updated_at = ?", time.Now().UTC()).
		Where("pc.id = ?", piece.ID).
		Exec(ctx)
	return err
}

// touch marks the set changed.
func touch(ctx context.Context, tx bun.Tx, pieceID string) error {
	_, err := tx.NewUpdate().Model((*models.ContentPiece)(nil)).
		Set("updated_at = ?", time.Now().UTC()).
		Where("pc.id = ?", pieceID).
		Exec(ctx)
	return err
}
