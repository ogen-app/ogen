package piece_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/piece"
)

func TestShift(t *testing.T) {
	f := newFixture(t)
	orig := f.post(t, postOpts{status: models.PostStatusReadyForPublish, scheduled: at(10, 7)})
	draft := f.post(t, postOpts{scheduled: at(11, 8)})
	failed := f.post(t, postOpts{status: models.PostStatusFailed, scheduled: at(12, 9)})
	manual := f.post(t, postOpts{status: models.PostStatusScheduledForManualPublish, scheduled: at(13, 10)})
	scheduled := f.post(t, postOpts{status: models.PostStatusScheduled, scheduled: at(14, 11)})
	published := f.post(t, postOpts{status: models.PostStatusPublished, scheduled: at(9, 12)})
	undated := f.post(t, postOpts{})
	f.link(t, orig.ID, draft.ID, failed.ID, manual.ID, scheduled.ID, published.ID, undated.ID)
	pieceID := *f.get(t, orig.ID).PieceID
	f.hub.changes()

	res, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: 2, ExceptPostID: draft.ID}, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Moved, []string{orig.ID, failed.ID, manual.ID}) {
		t.Errorf("moved = %v", res.Moved)
	}
	wantSkipped := []piece.Skipped{
		{PostID: published.ID, Reason: piece.SkipPublished},
		{PostID: scheduled.ID, Reason: piece.SkipScheduled},
		{PostID: undated.ID, Reason: piece.SkipUnscheduled},
	}
	if !slices.Equal(res.Skipped, wantSkipped) {
		t.Errorf("skipped = %+v, want %+v", res.Skipped, wantSkipped)
	}
	for id, want := range map[string]*time.Time{
		orig.ID: at(12, 7), failed.ID: at(14, 9), manual.ID: at(15, 10),
		draft.ID: at(11, 8), scheduled.ID: at(14, 11), published.ID: at(9, 12),
	} {
		if got := f.get(t, id).ScheduledAt; got == nil || !got.Equal(*want) {
			t.Errorf("%s at %v, want %v", id, got, want)
		}
	}
	if logs := f.logged(t, failed.ID, models.PostLogEventPieceShifted); len(logs) != 1 {
		t.Errorf("failed has %d piece_shifted logs", len(logs))
	}
	if got := f.hub.changes(); !slices.Equal(got, sorted(orig.ID+":shifted", failed.ID+":shifted", manual.ID+":shifted")) {
		t.Errorf("events = %v", got)
	}

	// Back the other way.
	if _, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: -2}, "user-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, orig.ID).ScheduledAt; !got.Equal(*at(10, 7)) {
		t.Errorf("after -2 days orig at %v", got)
	}
	if got := f.get(t, draft.ID).ScheduledAt; !got.Equal(*at(9, 8)) {
		t.Errorf("after -2 days draft at %v", got)
	}

	if _, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: 1, ExceptPostID: f.post(t, postOpts{}).ID}, "user-1"); !errors.Is(err, piece.ErrNotAMember) {
		t.Errorf("except a post outside the set = %v", err)
	}
	if _, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: "gone", Days: 1}, "user-1"); !errors.Is(err, piece.ErrPieceNotFound) {
		t.Errorf("missing set = %v", err)
	}
	theirs := tenantctx.With(context.Background(), otherTenant)
	if _, err := f.svc.Shift(theirs, piece.ShiftInput{PieceID: pieceID, Days: 1}, "user-1"); !errors.Is(err, piece.ErrPieceNotFound) {
		t.Errorf("another workspace's set = %v", err)
	}
}

// A post keeps its wall-clock time in the set's time zone across a DST change.
func TestShiftKeepsTheTimeOfDayAcrossDST(t *testing.T) {
	f := newFixture(t)
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	// 09:00 in Kyiv on Saturday 2027-03-27, the day before summer time.
	before := time.Date(2027, 3, 27, 9, 0, 0, 0, kyiv).UTC()
	a := f.post(t, postOpts{scheduled: &before})
	b := f.post(t, postOpts{scheduled: &before})
	f.link(t, a.ID, b.ID)
	pieceID := *f.get(t, a.ID).PieceID

	// Campaign c1's own zone is Kyiv.
	if _, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: 2}, "user-1"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2027, 3, 29, 9, 0, 0, 0, kyiv)
	if got := f.get(t, a.ID).ScheduledAt; !got.Equal(want) {
		t.Errorf("in the campaign's zone: %v, want %v (09:00 Kyiv)", got.In(kyiv), want)
	}
	// An explicit zone wins: one day on in UTC is 24 hours.
	if _, err := f.svc.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: 1, Location: time.UTC}, "user-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, a.ID).ScheduledAt; !got.Equal(want.Add(24 * time.Hour)) {
		t.Errorf("in UTC: %v", got)
	}
}

// A move that fails half way moves nothing.
func TestShiftMovesAllOrNone(t *testing.T) {
	f := newFixture(t)
	a := f.post(t, postOpts{scheduled: at(10, 9)})
	b := f.post(t, postOpts{scheduled: at(11, 9)})
	f.link(t, a.ID, b.ID)
	pieceID := *f.get(t, a.ID).PieceID

	calls := 0
	failing := f.svc.WithMoveDate(func(ctx context.Context, db bun.IDB, post *models.Post, to time.Time, actor string) error {
		calls++
		if calls == 2 {
			return errors.New("db down")
		}
		return f.dates.MoveDate(ctx, db, post, to, actor)
	})
	if _, err := failing.Shift(f.ctx, piece.ShiftInput{PieceID: pieceID, Days: 3}, "user-1"); err == nil {
		t.Fatal("want the failure")
	}
	for id, want := range map[string]*time.Time{a.ID: at(10, 9), b.ID: at(11, 9)} {
		if got := f.get(t, id).ScheduledAt; !got.Equal(*want) {
			t.Errorf("%s moved to %v after a failed shift", id, got)
		}
	}
	if logs := f.logged(t, a.ID, models.PostLogEventPieceShifted); len(logs) != 0 {
		t.Errorf("a failed shift left %d logs", len(logs))
	}
}

// MoveDate writes only the date: an edit saved after the post was loaded is
// kept.
func TestMoveDateKeepsAConcurrentEdit(t *testing.T) {
	f := newFixture(t)
	p := f.post(t, postOpts{scheduled: at(10, 9), content: "Before"})
	loaded := f.get(t, p.ID)
	stale := f.get(t, p.ID)
	edited := f.get(t, p.ID)
	edited.Content = "Autosaved meanwhile"
	if err := f.posts.Update(f.ctx, edited); err != nil {
		t.Fatal(err)
	}
	if err := f.dates.MoveDate(f.ctx, nil, loaded, *at(12, 9), "user-1"); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, p.ID)
	if got.Content != "Autosaved meanwhile" || !got.ScheduledAt.Equal(*at(12, 9)) {
		t.Errorf("after the move: content %q at %v", got.Content, got.ScheduledAt)
	}
	// Its date moved on since stale was loaded: the stale move is refused.
	if err := f.dates.MoveDate(f.ctx, nil, stale, *at(13, 9), "user-1"); err == nil {
		t.Error("a stale move was applied")
	}
}
