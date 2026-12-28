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
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
)

func TestShift(t *testing.T) {
	f := piecetest.New(t)
	orig := f.Post(t, piecetest.Opts{Status: models.PostStatusReadyForPublish, Scheduled: piecetest.At(10, 7)})
	draft := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(11, 8)})
	failed := f.Post(t, piecetest.Opts{Status: models.PostStatusFailed, Scheduled: piecetest.At(12, 9)})
	manual := f.Post(t, piecetest.Opts{Status: models.PostStatusScheduledForManualPublish, Scheduled: piecetest.At(13, 10)})
	scheduled := f.Post(t, piecetest.Opts{Status: models.PostStatusScheduled, Scheduled: piecetest.At(14, 11)})
	published := f.Post(t, piecetest.Opts{Status: models.PostStatusPublished, Scheduled: piecetest.At(9, 12)})
	undated := f.Post(t, piecetest.Opts{})
	f.Link(t, orig.ID, draft.ID, failed.ID, manual.ID, scheduled.ID, published.ID, undated.ID)
	pieceID := *f.Get(t, orig.ID).PieceID
	f.Hub.Changes()

	res, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: 2, ExceptPostID: draft.ID}, "user-1")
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
		orig.ID: piecetest.At(12, 7), failed.ID: piecetest.At(14, 9), manual.ID: piecetest.At(15, 10),
		draft.ID: piecetest.At(11, 8), scheduled.ID: piecetest.At(14, 11), published.ID: piecetest.At(9, 12),
	} {
		if got := f.Get(t, id).ScheduledAt; got == nil || !got.Equal(*want) {
			t.Errorf("%s at %v, want %v", id, got, want)
		}
	}
	if logs := f.Logged(t, failed.ID, models.PostLogEventPieceShifted); len(logs) != 1 {
		t.Errorf("failed has %d piece_shifted logs", len(logs))
	}
	if got := f.Hub.Changes(); !slices.Equal(got, sorted(orig.ID+":shifted", failed.ID+":shifted", manual.ID+":shifted")) {
		t.Errorf("events = %v", got)
	}

	// Back the other way.
	if _, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: -2}, "user-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.Get(t, orig.ID).ScheduledAt; !got.Equal(*piecetest.At(10, 7)) {
		t.Errorf("after -2 days orig at %v", got)
	}
	if got := f.Get(t, draft.ID).ScheduledAt; !got.Equal(*piecetest.At(9, 8)) {
		t.Errorf("after -2 days draft at %v", got)
	}

	if _, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: 1, ExceptPostID: f.Post(t, piecetest.Opts{}).ID}, "user-1"); !errors.Is(err, piece.ErrNotAMember) {
		t.Errorf("except a post outside the set = %v", err)
	}
	if _, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: "gone", Days: 1}, "user-1"); !errors.Is(err, piece.ErrPieceNotFound) {
		t.Errorf("missing set = %v", err)
	}
	theirs := tenantctx.With(context.Background(), piecetest.OtherTenant)
	if _, err := f.Svc.Shift(theirs, piece.ShiftInput{PieceID: pieceID, Days: 1}, "user-1"); !errors.Is(err, piece.ErrPieceNotFound) {
		t.Errorf("another workspace's set = %v", err)
	}
}

// A post keeps its wall-clock time in the set's time zone across a DST change.
func TestShiftKeepsTheTimeOfDayAcrossDST(t *testing.T) {
	f := piecetest.New(t)
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	// 09:00 in Kyiv on Saturday 2027-03-27, the day before summer time.
	before := time.Date(2027, 3, 27, 9, 0, 0, 0, kyiv).UTC()
	a := f.Post(t, piecetest.Opts{Scheduled: &before})
	b := f.Post(t, piecetest.Opts{Scheduled: &before})
	f.Link(t, a.ID, b.ID)
	pieceID := *f.Get(t, a.ID).PieceID

	// Campaign c1's own zone is Kyiv.
	if _, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: 2}, "user-1"); err != nil {
		t.Fatal(err)
	}
	want := time.Date(2027, 3, 29, 9, 0, 0, 0, kyiv)
	if got := f.Get(t, a.ID).ScheduledAt; !got.Equal(want) {
		t.Errorf("in the campaign's zone: %v, want %v (09:00 Kyiv)", got.In(kyiv), want)
	}
	// An explicit zone wins: one day on in UTC is 24 hours.
	if _, err := f.Svc.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: 1, Location: time.UTC}, "user-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.Get(t, a.ID).ScheduledAt; !got.Equal(want.Add(24 * time.Hour)) {
		t.Errorf("in UTC: %v", got)
	}
}

// A move that fails half way moves nothing.
func TestShiftMovesAllOrNone(t *testing.T) {
	f := piecetest.New(t)
	a := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(10, 9)})
	b := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(11, 9)})
	f.Link(t, a.ID, b.ID)
	pieceID := *f.Get(t, a.ID).PieceID

	calls := 0
	failing := f.Svc.WithMoveDate(func(ctx context.Context, db bun.IDB, post *models.Post, to time.Time, actor string) error {
		calls++
		if calls == 2 {
			return errors.New("db down")
		}
		return f.Dates.MoveDate(ctx, db, post, to, actor)
	})
	if _, err := failing.Shift(f.Ctx, piece.ShiftInput{PieceID: pieceID, Days: 3}, "user-1"); err == nil {
		t.Fatal("want the failure")
	}
	for id, want := range map[string]*time.Time{a.ID: piecetest.At(10, 9), b.ID: piecetest.At(11, 9)} {
		if got := f.Get(t, id).ScheduledAt; !got.Equal(*want) {
			t.Errorf("%s moved to %v after a failed shift", id, got)
		}
	}
	if logs := f.Logged(t, a.ID, models.PostLogEventPieceShifted); len(logs) != 0 {
		t.Errorf("a failed shift left %d logs", len(logs))
	}
}

// MoveDate writes only the date: an edit saved after the post was loaded is
// kept.
func TestMoveDateKeepsAConcurrentEdit(t *testing.T) {
	f := piecetest.New(t)
	p := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(10, 9), Content: "Before"})
	loaded := f.Get(t, p.ID)
	stale := f.Get(t, p.ID)
	edited := f.Get(t, p.ID)
	edited.Content = "Autosaved meanwhile"
	if err := f.Posts.Update(f.Ctx, edited); err != nil {
		t.Fatal(err)
	}
	if err := f.Dates.MoveDate(f.Ctx, nil, loaded, *piecetest.At(12, 9), "user-1"); err != nil {
		t.Fatal(err)
	}
	got := f.Get(t, p.ID)
	if got.Content != "Autosaved meanwhile" || !got.ScheduledAt.Equal(*piecetest.At(12, 9)) {
		t.Errorf("after the move: content %q at %v", got.Content, got.ScheduledAt)
	}
	// Its date moved on since stale was loaded: the stale move is refused.
	if err := f.Dates.MoveDate(f.Ctx, nil, stale, *piecetest.At(13, 9), "user-1"); err == nil {
		t.Error("a stale move was applied")
	}
}
