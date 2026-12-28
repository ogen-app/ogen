package piece

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/usecase/post_actions/logs"
)

// Errors of a link, each wrapped in a *PostError naming the post.
var (
	ErrSamePost          = errors.New("a post can't be linked to itself")
	ErrDifferentCampaign = errors.New("the post is in another campaign")
	ErrInAnotherPiece    = errors.New("the post is already an adaptation of another post")
)

// PostError is a write refused because of one of the posts it names: Err is
// ErrPostNotFound, ErrSamePost, ErrDifferentCampaign or ErrInAnotherPiece.
type PostError struct {
	Err    error
	PostID string
	// PieceID is the set the post is in, for ErrInAnotherPiece.
	PieceID string
}

func (e *PostError) Error() string { return e.Err.Error() + ": " + e.PostID }
func (e *PostError) Unwrap() error { return e.Err }

// Changes of a set, as post.piece_changed names them.
const (
	ChangeLinked    = "linked"
	ChangeDetached  = "detached"
	ChangeOriginal  = "original"
	ChangeDissolved = "dissolved"
	ChangeShifted   = "shifted"
)

// Change is what a write did to the posts of a set, for the events sent once
// it committed.
type Change struct {
	PieceID string
	// events maps each post the write changed to how.
	events map[string]string
}

func newChange(pieceID string) *Change {
	return &Change{PieceID: pieceID, events: map[string]string{}}
}

// tell records that the write changed posts the way change says.
func (c *Change) tell(change string, postIDs ...string) {
	for _, id := range postIDs {
		c.events[id] = change
	}
}

// Publish tells each post a committed write changed, best-effort: the write
// has committed, so a failure is dropped. A nil change tells nobody.
func (s *Service) Publish(c *Change, actor string) {
	if s.hub == nil || c == nil {
		return
	}
	for _, id := range slices.Sorted(maps.Keys(c.events)) {
		evID, err := models.NewID()
		if err != nil {
			return
		}
		_ = s.hub.Publish(context.Background(), eventhub.Event{
			ID:      evID,
			Topic:   "entity:post:" + id,
			Type:    "post.piece_changed",
			UserID:  actor,
			Payload: map[string]any{"pieceId": c.PieceID, "change": c.events[id]},
		})
	}
}

// log records event on post postID in tx; without a log repository it
// records nothing.
func (s *Service) log(ctx context.Context, tx bun.Tx, postID string, event models.PostLogEventType, actor, summary string, payload map[string]any) error {
	if s.logs == nil {
		return nil
	}
	id, err := models.NewID()
	if err != nil {
		return err
	}
	raw, _ := json.Marshal(payload)
	return s.logs.AppendTx(ctx, tx, &models.PostLog{
		ID: id, PostID: postID, EventType: event, Actor: actor, Summary: summary,
		Payload: logs.SanitizeAndCap(string(raw)),
	})
}

// inTx runs write in a transaction and publishes its change once it commits.
func (s *Service) inTx(ctx context.Context, actor string, write func(ctx context.Context, tx bun.Tx) (*Change, error)) error {
	var change *Change
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		change, err = write(ctx, tx)
		return err
	})
	if err != nil {
		return err
	}
	s.Publish(change, actor)
	return nil
}

// Link brings postIDs into postID's set as adaptations, making postID the
// original of a new set when it is in none. Each linked post records a
// version holding the original's current text. It is all or nothing: the
// first post, in request order, that can't be linked fails it with a
// *PostError and nothing is linked. A post already in the set is left as it
// is, so a link that changes nothing succeeds.
func (s *Service) Link(ctx context.Context, postID string, postIDs []string, actor string) error {
	postIDs = dedupe(postIDs)
	return s.inTx(ctx, actor, func(ctx context.Context, tx bun.Tx) (*Change, error) {
		others := slices.DeleteFunc(slices.Clone(postIDs), func(id string) bool { return id == postID })
		set, err := lockSet(ctx, tx, postID, others)
		if errors.Is(err, ErrPostNotFound) {
			return nil, &PostError{Err: ErrPostNotFound, PostID: postID}
		}
		if err != nil {
			return nil, err
		}
		join, err := linkable(set, postIDs)
		if err != nil || len(join) == 0 {
			return nil, err
		}
		return s.link(ctx, tx, set, join, actor)
	})
}

// linkable checks postIDs against the locked set and returns those not in it
// yet.
func linkable(set *lockedSet, postIDs []string) ([]string, error) {
	var join []string
	for _, id := range postIDs {
		b := set.others[id]
		switch {
		case id == set.post.ID:
			return nil, &PostError{Err: ErrSamePost, PostID: id}
		case b == nil:
			return nil, &PostError{Err: ErrPostNotFound, PostID: id}
		case b.CampaignID != set.post.CampaignID:
			return nil, &PostError{Err: ErrDifferentCampaign, PostID: id}
		case b.PieceID == nil:
			join = append(join, id)
		case set.piece == nil || *b.PieceID != set.piece.ID:
			return nil, &PostError{Err: ErrInAnotherPiece, PostID: id, PieceID: *b.PieceID}
		}
	}
	return join, nil
}

func (s *Service) link(ctx context.Context, tx bun.Tx, set *lockedSet, join []string, actor string) (*Change, error) {
	piece, created := set.piece, set.piece == nil
	var err error
	if created {
		if piece, err = ensure(ctx, tx, set.post); err != nil {
			return nil, err
		}
	} else if err := touch(ctx, tx, piece.ID); err != nil {
		return nil, err
	}
	versionID, err := Snapshot(ctx, tx, piece.OriginalPostID, actor)
	if err != nil {
		return nil, err
	}
	if _, err := tx.NewUpdate().Model((*models.Post)(nil)).
		Set("piece_id = ?", piece.ID).
		Set("adapted_from_version_id = ?", versionID).
		Where("po.id IN (?)", bun.List(join)).
		Exec(ctx); err != nil {
		return nil, fmt.Errorf("link the posts: %w", err)
	}
	for _, id := range join {
		if err := s.log(ctx, tx, id, models.PostLogEventPieceLinked, actor, "linked as an adaptation of #"+piece.OriginalPostID,
			map[string]any{"piece_id": piece.ID, "original_post_id": piece.OriginalPostID, "created": created}); err != nil {
			return nil, err
		}
	}
	change := newChange(piece.ID)
	change.tell(ChangeLinked, memberIDs(set.members)...)
	change.tell(ChangeLinked, set.post.ID)
	change.tell(ChangeLinked, join...)
	return change, nil
}

func dedupe(ids []string) []string {
	seen := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		if seen[id] {
			return true
		}
		seen[id] = true
		return false
	})
}

// Reasons a post leaves its set.
const (
	leaveDetached      = "detached"
	leaveMovedCampaign = "moved_campaign"
	leaveDeleted       = "deleted"
)

// Detach takes postID out of its set. It keeps the post's provenance
// (cloned_from_post_id). The set's original leaving hands the role to the
// earliest remaining post; a set left with one post dissolves.
func (s *Service) Detach(ctx context.Context, postID, actor string) error {
	return s.inTx(ctx, actor, func(ctx context.Context, tx bun.Tx) (*Change, error) {
		return s.leave(ctx, tx, postID, leaveDetached, actor)
	})
}

// LeaveTx takes postID out of its set before it is deleted, in the delete's
// transaction tx, so the original role is handed on (or the set dissolved)
// with the delete. A post in no set needs nothing: the change is nil. Publish
// the change once tx commits.
func (s *Service) LeaveTx(ctx context.Context, tx bun.Tx, postID, actor string) (*Change, error) {
	change, err := s.leave(ctx, tx, postID, leaveDeleted, actor)
	if errors.Is(err, ErrNotInPiece) {
		return nil, nil
	}
	return change, err
}

// DetachOnMoveTx takes postID out of its set before it moves to another
// campaign, in the edit's transaction tx. The returned func tells the set's
// posts once tx commits.
func (s *Service) DetachOnMoveTx(ctx context.Context, tx bun.Tx, postID, actor string) (func(), error) {
	change, err := s.leave(ctx, tx, postID, leaveMovedCampaign, actor)
	if errors.Is(err, ErrNotInPiece) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	return func() { s.Publish(change, actor) }, nil
}

// leave takes postID out of its set for reason.
func (s *Service) leave(ctx context.Context, tx bun.Tx, postID, reason, actor string) (*Change, error) {
	set, err := lockSet(ctx, tx, postID, nil)
	if err != nil {
		return nil, err
	}
	if set.piece == nil {
		return nil, ErrNotInPiece
	}
	piece := set.piece
	remaining := slices.DeleteFunc(slices.Clone(set.members), func(m models.Post) bool { return m.ID == postID })
	if err := clearMembership(ctx, tx, postID); err != nil {
		return nil, err
	}
	change := newChange(piece.ID)
	if reason != leaveDeleted {
		change.tell(ChangeDetached, postID)
	}
	detached := map[string]any{"piece_id": piece.ID, "reason": reason}

	switch {
	case len(remaining) < 2:
		if err := s.dissolve(ctx, tx, piece.ID, memberIDs(remaining), actor); err != nil {
			return nil, err
		}
		change.tell(ChangeDissolved, memberIDs(remaining)...)
	case piece.OriginalPostID == postID:
		heir := remaining[0].ID
		why := "original_detached"
		if reason == leaveDeleted {
			why = "original_deleted"
		}
		if err := s.setOriginal(ctx, tx, piece.ID, heir, postID, why, actor); err != nil {
			return nil, err
		}
		detached["new_original_post_id"] = heir
		change.tell(ChangeOriginal, memberIDs(remaining)...)
	default:
		if err := touch(ctx, tx, piece.ID); err != nil {
			return nil, err
		}
		change.tell(ChangeDetached, memberIDs(remaining)...)
	}
	// A deleted post's logs go with it.
	if reason != leaveDeleted {
		if err := s.log(ctx, tx, postID, models.PostLogEventPieceDetached, actor, "left its set", detached); err != nil {
			return nil, err
		}
	}
	return change, nil
}

// clearMembership takes posts out of their set, keeping their provenance.
func clearMembership(ctx context.Context, tx bun.Tx, postIDs ...string) error {
	if len(postIDs) == 0 {
		return nil
	}
	_, err := tx.NewUpdate().Model((*models.Post)(nil)).
		Set("piece_id = NULL").
		Set("adapted_from_version_id = NULL").
		Where("po.id IN (?)", bun.List(postIDs)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("take the posts out of their set: %w", err)
	}
	return nil
}

// dissolve deletes a set left with fewer than two posts and takes those
// posts out of it.
func (s *Service) dissolve(ctx context.Context, tx bun.Tx, pieceID string, left []string, actor string) error {
	if err := clearMembership(ctx, tx, left...); err != nil {
		return err
	}
	if _, err := tx.NewDelete().Model((*models.ContentPiece)(nil)).Where("pc.id = ?", pieceID).Exec(ctx); err != nil {
		return fmt.Errorf("delete the set: %w", err)
	}
	for _, id := range left {
		if err := s.log(ctx, tx, id, models.PostLogEventPieceDetached, actor, "its set dissolved",
			map[string]any{"piece_id": pieceID, "reason": "dissolved"}); err != nil {
			return err
		}
	}
	return nil
}

// MakeOriginal makes postID its set's original. Only the role changes, never
// a post's content; every other member is brought in step with the new
// original. Making the original the original changes nothing.
func (s *Service) MakeOriginal(ctx context.Context, postID, actor string) error {
	return s.inTx(ctx, actor, func(ctx context.Context, tx bun.Tx) (*Change, error) {
		set, err := lockSet(ctx, tx, postID, nil)
		if err != nil {
			return nil, err
		}
		if set.piece == nil {
			return nil, ErrNotInPiece
		}
		if set.piece.OriginalPostID == postID {
			return nil, nil
		}
		if err := s.setOriginal(ctx, tx, set.piece.ID, postID, set.piece.OriginalPostID, "made_original", actor); err != nil {
			return nil, err
		}
		change := newChange(set.piece.ID)
		change.tell(ChangeOriginal, memberIDs(set.members)...)
		return change, nil
	})
}

// setOriginal makes postID the set's original in place of previous, takes the
// set's idea from it and brings every member in step with it.
func (s *Service) setOriginal(ctx context.Context, tx bun.Tx, pieceID, postID, previous, reason, actor string) error {
	ideaID, err := firstIdea(ctx, tx, postID)
	if err != nil {
		return err
	}
	if _, err := tx.NewUpdate().Model((*models.ContentPiece)(nil)).
		Set("original_post_id = ?", postID).
		Set("idea_id = ?", ideaID).
		Set("updated_at = now()").
		Where("pc.id = ?", pieceID).
		Exec(ctx); err != nil {
		return fmt.Errorf("change the set's original: %w", err)
	}
	if err := s.rebase(ctx, tx, pieceID, actor); err != nil {
		return err
	}
	return s.log(ctx, tx, postID, models.PostLogEventPieceOriginalSet, actor, "became the original of its set",
		map[string]any{"piece_id": pieceID, "previous_original_post_id": previous, "reason": reason})
}
