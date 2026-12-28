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
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/calendarcheck"
)

// ErrPieceNotFound is returned when the set doesn't exist in this tenant.
var ErrPieceNotFound = errors.New("set not found")

// ErrNotAMember is returned when the post a shift leaves where it is isn't in
// the set.
var ErrNotAMember = errors.New("the post is not in the set")

// ErrShiftUnavailable is returned by Shift without WithMoveDate.
var ErrShiftUnavailable = errors.New("moving a set is not available")

// Reasons a shift leaves a member where it is.
const (
	// SkipPublished: its date is history.
	SkipPublished = "published"
	// SkipScheduled: Zernio holds its date; unscheduling moves it.
	SkipScheduled = "scheduled"
	// SkipUnscheduled: it has no date to move.
	SkipUnscheduled = "unscheduled"
)

// ShiftInput moves a set's posts by Days days.
type ShiftInput struct {
	PieceID string
	Days    int
	// ExceptPostID is a member left out, usually one the caller has just
	// moved itself; "" leaves none out.
	ExceptPostID string
	// Location is the time zone a day is counted in, so each post keeps its
	// wall-clock time across a DST change; nil is the campaign's.
	Location *time.Location
}

// Skipped is a member a shift left where it is, and why.
type Skipped struct {
	PostID string `json:"post_id"`
	Reason string `json:"reason" enums:"published,scheduled,unscheduled"`
}

// ShiftResult is which members moved and which stayed.
type ShiftResult struct {
	Moved   []string
	Skipped []Skipped
}

// Shift moves every member of a set by in.Days days, each exactly when a
// single post's date change would move it: published and scheduled members
// and those without a date stay, and are reported. The moves share one
// transaction, so a failure moves none.
func (s *Service) Shift(ctx context.Context, in ShiftInput, actor string) (*ShiftResult, error) {
	if s.moveDate == nil {
		return nil, ErrShiftUnavailable
	}
	res := &ShiftResult{Moved: []string{}, Skipped: []Skipped{}}
	err := s.inTx(ctx, actor, func(ctx context.Context, tx bun.Tx) (*Change, error) {
		piece, members, err := lockPiece(ctx, tx, in.PieceID)
		if err != nil {
			return nil, err
		}
		if in.ExceptPostID != "" && !slices.ContainsFunc(members, func(m models.Post) bool { return m.ID == in.ExceptPostID }) {
			return nil, ErrNotAMember
		}
		loc := in.Location
		if loc == nil {
			if loc, err = campaignLocation(ctx, tx, piece.CampaignID); err != nil {
				return nil, err
			}
		}
		return s.shiftMembers(ctx, tx, piece.ID, members, in, loc, actor, res)
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// shiftMembers moves each of the locked members but in.ExceptPostID by
// in.Days days in loc, recording in res which moved and which stayed.
func (s *Service) shiftMembers(ctx context.Context, tx bun.Tx, pieceID string, members []models.Post, in ShiftInput, loc *time.Location, actor string, res *ShiftResult) (*Change, error) {
	change := newChange(pieceID)
	for i := range members {
		m := &members[i]
		if m.ID == in.ExceptPostID {
			continue
		}
		if reason := shiftSkip(m); reason != "" {
			res.Skipped = append(res.Skipped, Skipped{PostID: m.ID, Reason: reason})
			continue
		}
		from := *m.ScheduledAt
		to := from.In(loc).AddDate(0, 0, in.Days).UTC()
		if err := s.moveDate(ctx, tx, m, to, actor); err != nil {
			return nil, fmt.Errorf("move post %s: %w", m.ID, err)
		}
		if err := s.log(ctx, tx, m.ID, models.PostLogEventPieceShifted, actor, "moved with its set",
			map[string]any{"piece_id": pieceID, "days": in.Days, "from": from, "to": to}); err != nil {
			return nil, err
		}
		res.Moved = append(res.Moved, m.ID)
		change.tell(ChangeShifted, m.ID)
	}
	if len(res.Moved) > 0 {
		if err := touch(ctx, tx, pieceID); err != nil {
			return nil, err
		}
	}
	return change, nil
}

// shiftSkip is why a shift leaves m where it is; "" when it moves. It is a
// single post's date rule: everything but a published or scheduled post can
// move, and only a post with a date has one to move.
func shiftSkip(m *models.Post) string {
	switch {
	case m.Status == models.PostStatusPublished:
		return SkipPublished
	case m.Status == models.PostStatusScheduled:
		return SkipScheduled
	case m.ScheduledAt == nil:
		return SkipUnscheduled
	}
	return ""
}

// lockPiece locks the set pieceID and then its posts, in id order, and
// returns them in member order.
func lockPiece(ctx context.Context, tx bun.Tx, pieceID string) (*models.ContentPiece, []models.Post, error) {
	piece := new(models.ContentPiece)
	err := tx.NewSelect().Model(piece).Where("pc.id = ?", pieceID).For("UPDATE").Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrPieceNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("lock the set: %w", err)
	}
	var members []models.Post
	if err := tx.NewSelect().Model(&members).
		Where("po.piece_id = ?", pieceID).
		OrderExpr("po.id").
		For("UPDATE").
		Scan(ctx); err != nil {
		return nil, nil, fmt.Errorf("lock the set's posts: %w", err)
	}
	slices.SortFunc(members, memberOrder)
	return piece, members, nil
}

// campaignLocation is the campaign's time zone, UTC when it has none.
func campaignLocation(ctx context.Context, tx bun.Tx, campaignID string) (*time.Location, error) {
	campaign := new(models.Campaign)
	if err := tx.NewSelect().Model(campaign).Column("c.id", "c.timezone").Where("c.id = ?", campaignID).Scan(ctx); err != nil {
		return nil, fmt.Errorf("read the campaign's time zone: %w", err)
	}
	return calendarcheck.Location(campaign), nil
}
