package update

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakePosts struct {
	repository.PostRepository
	updated []*models.Post
	omit    []string
	// movedOn makes UpdateWhileScheduled find the post no longer scheduled,
	// as if a cancel landed mid-request.
	movedOn bool
}

func (f *fakePosts) Update(_ context.Context, p *models.Post, omit ...string) error {
	f.updated = append(f.updated, p)
	f.omit = omit
	return nil
}

func (f *fakePosts) UpdateWhileScheduled(ctx context.Context, p *models.Post, _ string, omit ...string) (bool, error) {
	if f.movedOn {
		return false, nil
	}
	return true, f.Update(ctx, p, omit...)
}

func (f *fakePosts) UpdateTx(ctx context.Context, _ bun.IDB, p *models.Post, omit ...string) error {
	return f.Update(ctx, p, omit...)
}

func (f *fakePosts) UpdateWhileScheduledTx(ctx context.Context, _ bun.IDB, p *models.Post, held string, omit ...string) (bool, error) {
	return f.UpdateWhileScheduled(ctx, p, held, omit...)
}

func (f *fakePosts) GetByID(_ context.Context, id string) (*models.Post, error) {
	for _, p := range f.updated {
		if p.ID == id {
			return p, nil
		}
	}
	return nil, errors.New("not found")
}

type fakeLogs struct {
	repository.PostLogRepository
	entries []*models.PostLog
}

func (f *fakeLogs) Append(_ context.Context, e *models.PostLog) error {
	f.entries = append(f.entries, e)
	return nil
}

type fakeCampaigns struct {
	repository.CampaignRepository
	belongs bool
	calls   int
}

func (f *fakeCampaigns) PhaseBelongsToCampaign(context.Context, string, string) (bool, error) {
	f.calls++
	return f.belongs, nil
}

func input(post *models.Post, to models.PostStatus) Input {
	return Input{
		Post:             post,
		Status:           to,
		Apply:            func(p *models.Post) { p.Status = to },
		CampaignID:       post.CampaignID,
		PlatformID:       "pl",
		PlatformPostType: "text",
		Actor:            "u1",
	}
}

func TestUpdateRejections(t *testing.T) {
	ctx := t.Context()
	phase, other := "ph1", "ph2"
	at := time.Date(2026, 10, 8, 9, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		post   models.Post
		in     func(Input) Input
		belong bool
		check  func(t *testing.T, err error)
	}{
		{
			name: "invalid transition",
			post: models.Post{ID: "p", Status: models.PostStatusDraft},
			in:   func(in Input) Input { in.Status = models.PostStatusPublished; return in },
			check: func(t *testing.T, err error) {
				e, ok := errors.AsType[*TransitionError](err)
				if !ok || e.Error() != "invalid status transition from draft to published" {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "content locked",
			post: models.Post{ID: "p", Status: models.PostStatusScheduled},
			in: func(in Input) Input {
				in.Status = models.PostStatusScheduled
				in.MutatesLockedContent = true
				return in
			},
			check: func(t *testing.T, err error) {
				if e, ok := errors.AsType[*ContentLockedError](err); !ok || e.Status != models.PostStatusScheduled {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			// Zernio still holds the post: leaving scheduled by a PUT would
			// leave that copy queued to publish.
			name: "scheduled can't be unscheduled by an edit",
			post: models.Post{ID: "p", Status: models.PostStatusScheduled},
			in:   func(in Input) Input { in.Status = models.PostStatusReadyForPublish; return in },
			check: func(t *testing.T, err error) {
				if e, ok := errors.AsType[*LeaveScheduledError](err); !ok || e.To != models.PostStatusReadyForPublish {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "scheduled can't be retimed by an edit",
			post: models.Post{ID: "p", Status: models.PostStatusScheduled, ScheduledAt: &at},
			in: func(in Input) Input {
				in.Status = models.PostStatusScheduled
				in.ScheduledAt = new(at.Add(time.Hour))
				return in
			},
			check: func(t *testing.T, err error) {
				if _, ok := errors.AsType[*ContentLockedError](err); !ok {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "scheduled can't change account by an edit",
			post: models.Post{ID: "p", Status: models.PostStatusScheduled, ScheduledAt: &at, SocialAccountID: "acc-1"},
			in: func(in Input) Input {
				in.Status = models.PostStatusScheduled
				in.ScheduledAt = &at
				in.SocialAccountID = "acc-2"
				return in
			},
			check: func(t *testing.T, err error) {
				if _, ok := errors.AsType[*ContentLockedError](err); !ok {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "platform required",
			post: models.Post{ID: "p", Status: models.PostStatusDraft},
			in: func(in Input) Input {
				in.Status = models.PostStatusReadyForPublish
				in.PlatformID = ""
				return in
			},
			check: func(t *testing.T, err error) {
				if e, ok := errors.AsType[*ValidationError](err); !ok || e.Msg != `platform_id is required when status is "ready_for_publish"` {
					t.Fatalf("got %v", err)
				}
			},
		},
		{
			name: "foreign phase",
			post: models.Post{ID: "p", Status: models.PostStatusDraft, CampaignTypePhaseID: &other},
			in:   func(in Input) Input { in.Status = models.PostStatusDraft; in.PhaseID = &phase; return in },
			check: func(t *testing.T, err error) {
				if !errors.Is(err, ErrInvalidPhase) {
					t.Fatalf("got %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			posts, logs := &fakePosts{}, &fakeLogs{}
			svc := &Service{Posts: posts, Logs: logs, Campaigns: &fakeCampaigns{belongs: tt.belong}}
			post := tt.post
			_, err := svc.Update(ctx, tt.in(input(&post, models.PostStatusDraft)))
			tt.check(t, err)
			if len(posts.updated) != 0 {
				t.Fatal("rejected edit must not persist")
			}
		})
	}
}

func TestUpdateTransitionBlockedIsLogged(t *testing.T) {
	logs := &fakeLogs{}
	svc := &Service{Posts: &fakePosts{}, Logs: logs}
	post := &models.Post{ID: "p", Status: models.PostStatusDraft}
	_, _ = svc.Update(t.Context(), input(post, models.PostStatusPublished))
	if len(logs.entries) != 1 || logs.entries[0].EventType != models.PostLogEventStateTransitionBlocked || logs.entries[0].Actor != "u1" {
		t.Fatalf("entries = %+v", logs.entries)
	}
}

func TestUpdateLeaveScheduledIsLogged(t *testing.T) {
	logs := &fakeLogs{}
	svc := &Service{Posts: &fakePosts{}, Logs: logs}
	post := &models.Post{ID: "p", Status: models.PostStatusScheduled}
	_, _ = svc.Update(t.Context(), input(post, models.PostStatusDraft))
	if len(logs.entries) != 1 || logs.entries[0].EventType != models.PostLogEventStateTransitionBlocked ||
		logs.entries[0].Payload != `{"reason":"use_cancel_endpoint"}` {
		t.Fatalf("entries = %+v", logs.entries)
	}
}

func TestUpdateScheduledNoOpSavePasses(t *testing.T) {
	// A client echoing the post back unchanged, its timestamp at millisecond
	// precision, isn't an edit of the locked date.
	posts := &fakePosts{}
	svc := &Service{Posts: posts}
	at := time.Date(2026, 10, 8, 9, 0, 0, 123456000, time.UTC)
	post := &models.Post{ID: "p", Status: models.PostStatusScheduled, ScheduledAt: &at, SocialAccountID: "acc-1"}
	in := input(post, models.PostStatusScheduled)
	in.ScheduledAt = new(at.Truncate(time.Millisecond))
	in.SocialAccountID = "acc-1"
	if _, err := svc.Update(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if len(posts.updated) != 1 {
		t.Fatal("a no-op save of a scheduled post must persist")
	}
}

func TestUpdateScheduledRejectedWhenCancelLandsMidRequest(t *testing.T) {
	posts, logs := &fakePosts{movedOn: true}, &fakeLogs{}
	svc := &Service{Posts: posts, Logs: logs}
	post := &models.Post{ID: "p", Status: models.PostStatusScheduled}
	_, err := svc.Update(t.Context(), input(post, models.PostStatusScheduled))
	if !errors.Is(err, ErrScheduleChanged) {
		t.Fatalf("err = %v, want ErrScheduleChanged", err)
	}
	if len(posts.updated) != 0 || len(logs.entries) != 0 {
		t.Fatalf("a rejected edit must not persist or log: updated=%d logs=%d", len(posts.updated), len(logs.entries))
	}
}

func TestUpdatePersistsAndLogsTransition(t *testing.T) {
	posts, logs := &fakePosts{}, &fakeLogs{}
	camps := &fakeCampaigns{belongs: true}
	svc := &Service{Posts: posts, Logs: logs, Campaigns: camps}
	phase := "ph1"
	post := &models.Post{ID: "p", CampaignID: "c1", Status: models.PostStatusFailed, CampaignTypePhaseID: &phase}
	in := input(post, models.PostStatusReadyForPublish)
	in.PhaseID = &phase
	in.Omit = []string{"used_asset_ids"}

	res, err := svc.Update(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	if res.Post != post || post.Status != models.PostStatusReadyForPublish {
		t.Fatalf("result %+v", res)
	}
	if camps.calls != 0 {
		t.Fatal("an unchanged phase must not be re-checked")
	}
	if len(posts.omit) != 1 || posts.omit[0] != "used_asset_ids" {
		t.Fatalf("omit = %v", posts.omit)
	}
	var types []models.PostLogEventType
	for _, e := range logs.entries {
		types = append(types, e.EventType)
	}
	want := []models.PostLogEventType{models.PostLogEventStateTransition, models.PostLogEventUserRetry}
	if len(types) != 2 || types[0] != want[0] || types[1] != want[1] {
		t.Fatalf("log types = %v, want %v", types, want)
	}
}

type fakeVersions struct {
	repository.PostVersionRepository
	latest  *models.PostVersion
	created []*models.PostVersion
}

func (f *fakeVersions) GetLatestByPostID(context.Context, string) (*models.PostVersion, error) {
	return f.latest, nil
}

func (f *fakeVersions) CreateNext(_ context.Context, v *models.PostVersion) error {
	f.created = append(f.created, v)
	return nil
}

func TestUpdateMarkedReadySnapshotsContent(t *testing.T) {
	cases := []struct {
		name   string
		from   models.PostStatus
		to     models.PostStatus
		latest *models.PostVersion
		want   int
	}{
		{"draft to ready snapshots", models.PostStatusDraft, models.PostStatusReadyForPublish, &models.PostVersion{Content: "older"}, 1},
		{"identical latest version is reused", models.PostStatusDraft, models.PostStatusReadyForPublish, &models.PostVersion{Content: "body"}, 0},
		{"no version yet snapshots", models.PostStatusFailed, models.PostStatusReadyForPublish, nil, 1},
		{"back to draft does not", models.PostStatusReadyForPublish, models.PostStatusDraft, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			versions := &fakeVersions{latest: tc.latest}
			svc := &Service{Posts: &fakePosts{}, Logs: &fakeLogs{}, Versions: versions}
			post := &models.Post{ID: "p", CampaignID: "c1", Content: "body", Status: tc.from}
			if _, err := svc.Update(t.Context(), input(post, tc.to)); err != nil {
				t.Fatal(err)
			}
			if len(versions.created) != tc.want {
				t.Fatalf("created %d versions, want %d", len(versions.created), tc.want)
			}
			if tc.want == 1 {
				v := versions.created[0]
				if v.Content != "body" || v.Note != models.PostVersionNoteMarkedReady || v.Creator != models.PostVersionCreatorSystem {
					t.Fatalf("snapshot = %+v", v)
				}
			}
		})
	}
}

func TestApplyThreadSegmentsClearsNonThread(t *testing.T) {
	p := &models.Post{PlatformPostType: "text", ThreadSegments: models.ThreadSegments{{Content: "x"}}}
	ApplyThreadSegments(p, 280)
	if p.ThreadSegments == nil || len(p.ThreadSegments) != 0 {
		t.Fatalf("segments = %#v", p.ThreadSegments)
	}
	if ThreadLimitOf(nil) != 0 {
		t.Fatal("nil platform must mean unknown limit")
	}
}

func TestHasValidationErrors(t *testing.T) {
	if HasValidationErrors(map[string][]platforms.ValidationError{"x": nil}) {
		t.Fatal("empty lists pass")
	}
	if !HasValidationErrors(map[string][]platforms.ValidationError{"x": {{Rule: "r"}}}) {
		t.Fatal("a listed error fails")
	}
}

// Writing a planned post's body makes it a draft, whatever status the client
// echoed back; without a body it stays planned, and it can't skip drafting.
func TestUpdatePlannedBecomesDraftWithABody(t *testing.T) {
	posts, logs := &fakePosts{}, &fakeLogs{}
	svc := &Service{Posts: posts, Logs: logs}

	post := &models.Post{ID: "p", CampaignID: "c1", Status: models.PostStatusPlanned}
	in := input(post, models.PostStatusPlanned)
	in.Content = "The body."
	in.Apply = func(p *models.Post) { p.Status, p.Content = models.PostStatusPlanned, "The body." }
	if _, err := svc.Update(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if post.Status != models.PostStatusDraft || len(logs.entries) != 1 || *logs.entries[0].ToStatus != models.PostStatusDraft {
		t.Fatalf("status = %s, logs = %d", post.Status, len(logs.entries))
	}
	if saved := posts.updated[len(posts.updated)-1]; saved.Content != "The body." || saved.Status != models.PostStatusDraft {
		t.Fatalf("saved %q as %s, want the body as a draft", saved.Content, saved.Status)
	}

	post = &models.Post{ID: "p2", CampaignID: "c1", Status: models.PostStatusPlanned}
	in = input(post, models.PostStatusPlanned)
	in.PlatformID, in.PlatformPostType = "", "" // a planned post may lack a target
	if _, err := svc.Update(t.Context(), in); err != nil || post.Status != models.PostStatusPlanned {
		t.Fatalf("theses-only edit: status = %s, err = %v", post.Status, err)
	}

	// Asking for ready_for_publish with the first body still only drafts it.
	post = &models.Post{ID: "p3", CampaignID: "c1", Status: models.PostStatusPlanned}
	in = input(post, models.PostStatusReadyForPublish)
	in.Content = "The body."
	if _, err := svc.Update(t.Context(), in); err != nil || post.Status != models.PostStatusDraft {
		t.Fatalf("planned → ready with a body: status = %s, err = %v, want a draft", post.Status, err)
	}

	// Without a body it can't skip drafting.
	post = &models.Post{ID: "p4", CampaignID: "c1", Status: models.PostStatusPlanned}
	in = input(post, models.PostStatusReadyForPublish)
	if _, err := svc.Update(t.Context(), in); !isTransition(err) {
		t.Fatalf("planned → ready without a body: err = %v, want a transition error", err)
	}
}

func TestRequirePlatformIfNotDraft(t *testing.T) {
	if err := RequirePlatformIfNotDraft(models.PostStatusDraft, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := RequirePlatformIfNotDraft(models.PostStatusPlanned, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := RequirePlatformIfNotDraft(models.PostStatusScheduled, "pl", ""); err == nil {
		t.Fatal("missing post type must fail")
	}
}

func isTransition(err error) bool {
	_, ok := errors.AsType[*TransitionError](err)
	return ok
}
