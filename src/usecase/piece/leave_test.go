package piece_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
	"github.com/ogen-app/ogen/src/usecase/post_actions/schedule"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
	"github.com/ogen-app/ogen/src/usecase/post_actions/withdraw"
)

type withdrawals struct {
	tasks []queues.WithdrawZernioPostTask
}

func (w *withdrawals) EnqueueWithdrawTx(_ context.Context, _ *sql.Tx, task queues.WithdrawZernioPostTask) error {
	w.tasks = append(w.tasks, task)
	return nil
}

func withdrawWith(f *piecetest.Fixture, jobs *withdrawals) *withdraw.Service {
	return withdraw.New(f.DB, f.Posts, nil, f.Logs, jobs, nil).WithPieces(f.Svc)
}

func TestDeletingAMember(t *testing.T) {
	f := piecetest.New(t)
	jobs := &withdrawals{}
	del := withdrawWith(f, jobs)
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(12, 9)})
	c := f.Post(t, piecetest.Opts{Status: models.PostStatusScheduled, Scheduled: piecetest.At(11, 9)})
	if _, err := f.DB.NewUpdate().Model((*models.Post)(nil)).Set("publisher_post_id = 'z-c'").Where("id = ?", c.ID).Exec(f.Ctx); err != nil {
		t.Fatal(err)
	}
	f.Link(t, a.ID, b.ID, c.ID)
	f.Hub.Changes()

	// The original goes: the earliest remaining post (c, on the 11th) takes
	// over in the delete's transaction.
	if ok, err := del.DeletePost(f.Ctx, f.Get(t, a.ID), "user-1", activity.SourceAPI); err != nil || !ok {
		t.Fatalf("delete original = %v, %v", ok, err)
	}
	orig, members := f.Members(t, b.ID)
	if orig != c.ID || !slices.Equal(members, []string{c.ID, b.ID}) {
		t.Fatalf("set after the delete = %s %v", orig, members)
	}
	vID, _ := f.LatestVersion(t, c.ID)
	if f.Version(t, b.ID) != vID {
		t.Errorf("b adapted from %q, want the new original's %s", f.Version(t, b.ID), vID)
	}
	if logs := f.Logged(t, c.ID, models.PostLogEventPieceOriginalSet); len(logs) != 1 {
		t.Errorf("the hand-over left %d logs on the new original", len(logs))
	}
	if got := f.Hub.Changes(); !slices.Equal(got, sorted(b.ID+":original", c.ID+":original")) {
		t.Errorf("events = %v", got)
	}

	// A scheduled member still has its Zernio copy withdrawn; one post left
	// dissolves the set.
	if ok, err := del.DeletePost(f.Ctx, f.Get(t, c.ID), "user-1", activity.SourceAPI); err != nil || !ok {
		t.Fatalf("delete scheduled member = %v, %v", ok, err)
	}
	if len(jobs.tasks) != 1 || jobs.tasks[0].PublisherPostID != "z-c" {
		t.Errorf("withdrawals = %+v", jobs.tasks)
	}
	if p := f.Get(t, b.ID); p.PieceID != nil || p.Piece != nil {
		t.Errorf("b still in set %v", p.PieceID)
	}
	if f.PieceCount(t) != 0 {
		t.Errorf("%d sets left", f.PieceCount(t))
	}
}

// A delete that finds the post published rolls back, and its set with it.
func TestDeleteOfAPublishedMemberLeavesTheSet(t *testing.T) {
	f := piecetest.New(t)
	del := withdrawWith(f, &withdrawals{})
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	f.Link(t, a.ID, b.ID)
	loaded := f.Get(t, a.ID)
	if _, err := f.DB.NewUpdate().Model((*models.Post)(nil)).Set("status = ?", models.PostStatusPublished).Where("id = ?", a.ID).Exec(f.Ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := del.DeletePost(f.Ctx, loaded, "user-1", activity.SourceAPI); !errors.Is(err, withdraw.ErrPublished) {
		t.Fatalf("err = %v, want ErrPublished", err)
	}
	if orig, members := f.Members(t, b.ID); orig != a.ID || len(members) != 2 {
		t.Errorf("set after the refused delete = %s %v", orig, members)
	}
}

// edit builds the PUT of post p moving it to campaign.
func moveTo(p *models.Post, campaign string, status models.PostStatus) update.Input {
	return update.Input{
		Post: p, Status: status,
		Apply:      func(p *models.Post) { p.CampaignID = campaign },
		CampaignID: campaign, PlatformID: p.PlatformID, PlatformPostType: p.PlatformPostType,
		Title: p.Title, Content: p.Content, ScheduledAt: p.ScheduledAt, SocialAccountID: p.SocialAccountID,
		Actor: "user-1",
	}
}

func TestMovingAMemberToAnotherCampaign(t *testing.T) {
	f := piecetest.New(t)
	upd := &update.Service{DB: f.DB, Detacher: f.Svc, Posts: f.Posts, Logs: f.Logs}
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	c := f.Post(t, piecetest.Opts{})
	f.Link(t, a.ID, b.ID, c.ID)

	// Loaded while a was still in its set.
	stale := f.Get(t, a.ID)
	// The original moves: it leaves first, so b takes over.
	if _, err := upd.Update(f.Ctx, moveTo(f.Get(t, a.ID), "c2", models.PostStatusDraft)); err != nil {
		t.Fatal(err)
	}
	moved := f.Get(t, a.ID)
	if moved.CampaignID != "c2" || moved.PieceID != nil {
		t.Fatalf("moved post in %s, set %v", moved.CampaignID, moved.PieceID)
	}
	if orig, members := f.Members(t, b.ID); orig != b.ID || !slices.Equal(members, []string{b.ID, c.ID}) {
		t.Fatalf("set left behind = %s %v", orig, members)
	}
	if logs := f.Logged(t, a.ID, models.PostLogEventPieceDetached); len(logs) != 1 || !jsonHas(logs[0].Payload, "moved_campaign") {
		t.Errorf("moved post logs = %+v", logs)
	}

	// A whole-record write of the moved post, loaded before, can't bring its
	// set back.
	if err := f.Posts.Update(f.Ctx, stale); err != nil {
		t.Fatal(err)
	}
	if p := f.Get(t, a.ID); p.PieceID != nil {
		t.Errorf("a PUT brought back set %s", *p.PieceID)
	}

	// An edit that keeps the campaign leaves the set alone.
	if _, err := upd.Update(f.Ctx, moveTo(f.Get(t, c.ID), "c1", models.PostStatusDraft)); err != nil {
		t.Fatal(err)
	}
	if p := f.Get(t, c.ID); p.PieceID == nil {
		t.Error("an edit in place took c out of its set")
	}

	// The next move leaves one post: the set dissolves.
	if _, err := upd.Update(f.Ctx, moveTo(f.Get(t, c.ID), "c2", models.PostStatusDraft)); err != nil {
		t.Fatal(err)
	}
	if p := f.Get(t, b.ID); p.PieceID != nil || f.PieceCount(t) != 0 {
		t.Errorf("b in %v, %d sets", p.PieceID, f.PieceCount(t))
	}
}

// A post linked after the edit loaded it still leaves its set on the move:
// membership is read under the edit's lock, not from the loaded post.
func TestAMoveOfAPostLinkedSinceItWasLoaded(t *testing.T) {
	f := piecetest.New(t)
	upd := &update.Service{DB: f.DB, Detacher: f.Svc, Posts: f.Posts, Logs: f.Logs}
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	c := f.Post(t, piecetest.Opts{})
	loaded := f.Get(t, b.ID)
	f.Link(t, a.ID, b.ID, c.ID)

	if _, err := upd.Update(f.Ctx, moveTo(loaded, "c2", models.PostStatusDraft)); err != nil {
		t.Fatalf("move of a post linked since it was loaded: %v", err)
	}
	if p := f.Get(t, b.ID); p.CampaignID != "c2" || p.PieceID != nil {
		t.Fatalf("b = campaign %s, set %v", p.CampaignID, p.PieceID)
	}
	if orig, members := f.Members(t, a.ID); orig != a.ID || !slices.Equal(members, []string{a.ID, c.ID}) {
		t.Errorf("set left behind = %s %v", orig, members)
	}
}

// A move that fails its checks, or whose write fails, leaves the set intact.
func TestAFailedMoveLeavesTheSet(t *testing.T) {
	f := piecetest.New(t)
	upd := &update.Service{DB: f.DB, Detacher: f.Svc, Posts: f.Posts, Logs: f.Logs}
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	f.Link(t, a.ID, b.ID)

	// Refused by the state machine before anything is written.
	_, err := upd.Update(f.Ctx, moveTo(f.Get(t, b.ID), "c2", models.PostStatusPublished))
	if _, ok := errors.AsType[*update.TransitionError](err); !ok {
		t.Fatalf("err = %v, want a TransitionError", err)
	}
	// The write fails on a phase of another campaign type, after the detach
	// ran in its transaction.
	for _, q := range []string{
		`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('other-type', 'other', FALSE, 'default')`,
		`INSERT INTO campaigns_types_phases (id, campaign_type_id, name, sequence) VALUES ('ph-other', 'other-type', 'Other', 1)`,
	} {
		if _, err := f.DB.ExecContext(f.Ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	in := moveTo(f.Get(t, b.ID), "c2", models.PostStatusDraft)
	in.PhaseID = new("ph-other")
	in.Apply = func(p *models.Post) { p.CampaignID, p.CampaignTypePhaseID = "c2", in.PhaseID }
	if _, err := upd.Update(f.Ctx, in); !errors.Is(err, update.ErrInvalidPhase) {
		t.Fatalf("err = %v, want ErrInvalidPhase", err)
	}
	if orig, members := f.Members(t, a.ID); orig != a.ID || len(members) != 2 {
		t.Errorf("set after the failed moves = %s %v", orig, members)
	}
	if p := f.Get(t, b.ID); p.CampaignID != "c1" {
		t.Errorf("b moved to %s", p.CampaignID)
	}
}

// A move that also schedules leaves the set inside the schedule's own
// transaction.
func TestAMoveThatSchedulesLeavesTheSet(t *testing.T) {
	f := piecetest.New(t)
	sched := schedule.New(f.DB, f.Posts, repository.NewPlatformRepository(f.DB), nil, nil, f.Logs, nil, nil)
	upd := &update.Service{DB: f.DB, Detacher: f.Svc, Posts: f.Posts, Logs: f.Logs, Schedule: sched}
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{Status: models.PostStatusReadyForPublish})
	f.Link(t, a.ID, b.ID)

	in := moveTo(f.Get(t, b.ID), "c2", models.PostStatusScheduled)
	in.ScheduledAt = piecetest.At(20, 9)
	in.Apply = func(p *models.Post) { p.CampaignID, p.ScheduledAt = "c2", piecetest.At(20, 9) }
	if _, err := upd.Update(f.Ctx, in); err != nil {
		t.Fatal(err)
	}
	p := f.Get(t, b.ID)
	if p.CampaignID != "c2" || p.PieceID != nil || p.Status != models.PostStatusScheduledForManualPublish {
		t.Fatalf("b = campaign %s, set %v, status %s", p.CampaignID, p.PieceID, p.Status)
	}
	if f.PieceCount(t) != 0 {
		t.Errorf("%d sets, want the set of two dissolved", f.PieceCount(t))
	}
}

// A write that moves a post in a set without taking it out first fails.
func TestTheDatabaseRefusesASetAcrossCampaigns(t *testing.T) {
	f := piecetest.New(t)
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	f.Link(t, a.ID, b.ID)
	_, err := f.DB.NewUpdate().Model((*models.Post)(nil)).Set("campaign_id = 'c2'").Where("id = ?", b.ID).Exec(f.Ctx)
	if !repository.IsConstraintViolation(err, repository.ConstraintPieceSameCampaign) {
		t.Fatalf("err = %v, want the posts_piece_same_campaign violation", err)
	}
}

func jsonHas(payload, s string) bool {
	return strings.Contains(payload, s)
}
