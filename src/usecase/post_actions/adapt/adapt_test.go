package adapt_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
)

const xPlatform = "81mUCmc2xsKd"

// writer is a fake writer: it counts calls and how many run at once.
type writer struct {
	calls, inFlight, maxInFlight atomic.Int32
	delay                        time.Duration
	fail                         map[string]error // by platform
}

func (w *writer) write(ctx context.Context, postID, platformID, postType string) (string, string, error) {
	w.calls.Add(1)
	n := w.inFlight.Add(1)
	defer w.inFlight.Add(-1)
	for {
		m := w.maxInFlight.Load()
		if n <= m || w.maxInFlight.CompareAndSwap(m, n) {
			break
		}
	}
	select {
	case <-time.After(w.delay):
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	if err := w.fail[platformID]; err != nil {
		return "", "", err
	}
	return "Written for " + platformID, postType, nil
}

type harness struct {
	*piecetest.Fixture
	svc    *adapt.Service
	writer *writer
	spend  error
}

func newHarness(t *testing.T) *harness {
	f := piecetest.New(t)
	h := &harness{Fixture: f, writer: &writer{}}
	cloneSvc := clone.New(f.DB, f.Posts, repository.NewPostVersionRepository(f.DB), repository.NewPostAttachmentRepository(f.DB),
		repository.NewPlatformRepository(f.DB), f.Logs, nil, nil).WithPieces(f.Svc)
	h.svc = adapt.New(f.DB, f.Posts, repository.NewPlatformRepository(f.DB), f.Svc, cloneSvc, nil, h.writer.write,
		func(context.Context) error { return h.spend })
	return h
}

func (h *harness) adapt(t *testing.T, postID string, in adapt.Input) *adapt.Result {
	t.Helper()
	if in.Actor == "" {
		in.Actor = "user-1"
	}
	res, err := h.svc.Adapt(h.Ctx, postID, in)
	if err != nil {
		t.Fatalf("adapt: %v", err)
	}
	return res
}

func (h *harness) account(t *testing.T, id, platform string) {
	t.Helper()
	if _, err := h.DB.ExecContext(h.Ctx, `INSERT INTO social_accounts (id, tenant_id, platform, profile_id, username, display_name, is_active, raw_json, connected_at, last_synced_at)
		VALUES (?, 'default', ?, 'prof', ?, ?, TRUE, '{}', now(), now())`, id, platform, id, id); err != nil {
		t.Fatalf("seed account: %v", err)
	}
}

func targets(ids ...string) []adapt.Target {
	out := make([]adapt.Target, len(ids))
	for i, id := range ids {
		out[i] = adapt.Target{PlatformID: id}
	}
	return out
}

func refusal(t *testing.T, err error, code string) {
	t.Helper()
	if e, ok := errors.AsType[*adapt.Error](err); !ok || e.Code != code {
		t.Errorf("err = %v, want %s", err, code)
	}
}

func TestAdaptValidatesEverythingFirst(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	h.account(t, "acc-li", "linkedin")
	h.account(t, "acc-off", "linkedin")
	if _, err := h.DB.ExecContext(h.Ctx, `UPDATE social_accounts SET is_active = FALSE WHERE id = 'acc-off'`); err != nil {
		t.Fatal(err)
	}
	base := adapt.Input{Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, Actor: "user-1"}
	with := func(f func(*adapt.Input)) adapt.Input { in := base; f(&in); return in }
	for code, in := range map[string]adapt.Input{
		adapt.CodeNoTargets:      base,
		adapt.CodeTooManyTargets: with(func(in *adapt.Input) { in.Targets = make([]adapt.Target, 9) }),
		adapt.CodeDuplicate:      with(func(in *adapt.Input) { in.Targets = targets(piecetest.Threads, piecetest.Threads) }),
		adapt.CodeInvalidPlatfrm: with(func(in *adapt.Input) { in.Targets = targets("nope") }),
		adapt.CodeInvalidType: with(func(in *adapt.Input) {
			in.Targets = []adapt.Target{{PlatformID: piecetest.Threads, PostType: "article"}}
		}),
		adapt.CodeAccountGone: with(func(in *adapt.Input) {
			in.Targets = []adapt.Target{{PlatformID: piecetest.Threads, SocialAccountID: "acc-li"}}
		}),
		adapt.CodeInvalidMode:  with(func(in *adapt.Input) { in.Targets, in.Mode = targets(piecetest.Threads), "translate" }),
		adapt.CodeInvalidSched: with(func(in *adapt.Input) { in.Targets, in.Schedule = targets(piecetest.Threads), "later" }),
		adapt.CodeInvalidDraft: {Drafts: []adapt.Draft{{Target: adapt.Target{PlatformID: piecetest.Threads}}}, Actor: "user-1"},
	} {
		_, err := h.svc.Adapt(h.Ctx, orig.ID, in)
		refusal(t, err, code)
	}
	// An inactive account on the right platform is unusable too.
	_, err := h.svc.Adapt(h.Ctx, orig.ID, with(func(in *adapt.Input) {
		in.Targets = []adapt.Target{{PlatformID: piecetest.LinkedIn, SocialAccountID: "acc-off"}}
	}))
	refusal(t, err, adapt.CodeAccountGone)
	if _, err := h.svc.Adapt(h.Ctx, "gone", base); !errors.Is(err, adapt.ErrPostNotFound) {
		t.Errorf("missing post = %v", err)
	}
	if h.PieceCount(t) != 0 || h.writer.calls.Load() != 0 {
		t.Errorf("a refused request left %d sets, %d writer calls", h.PieceCount(t), h.writer.calls.Load())
	}
}

func TestAdaptRewritesIntoTheSet(t *testing.T) {
	h := newHarness(t)
	h.writer.delay = 30 * time.Millisecond
	h.account(t, "acc-li-2", "linkedin")
	orig := h.Post(t, piecetest.Opts{Title: "Launch", Content: "The launch post"})
	var progress atomic.Int32
	res := h.adapt(t, orig.ID, adapt.Input{
		Targets: []adapt.Target{
			{PlatformID: piecetest.Threads}, {PlatformID: xPlatform}, {PlatformID: "zBU1zqVICGfk"}, {PlatformID: "rzgpTkARLH0L"},
			// The original's own platform, another account: copied, not written.
			{PlatformID: piecetest.LinkedIn, SocialAccountID: "acc-li-2"},
		},
		Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled,
		Progress: func(adapt.TargetResult) { progress.Add(1) },
	})
	if len(res.Posts) != 5 || len(res.Failed) != 0 {
		t.Fatalf("posts %d, failed %+v", len(res.Posts), res.Failed)
	}
	if n := h.writer.calls.Load(); n != 4 {
		t.Errorf("%d writer calls, want 4 (the LinkedIn copy is copied)", n)
	}
	if m := h.writer.maxInFlight.Load(); m > 3 {
		t.Errorf("%d writer calls at once, want at most 3", m)
	}
	if progress.Load() != 5 {
		t.Errorf("progress called %d times", progress.Load())
	}
	vID, _ := h.LatestVersion(t, orig.ID)
	for i, p := range res.Posts {
		if p.Piece == nil || p.Piece.OriginalPostID != orig.ID || p.AdaptedFromVersionID == nil || *p.AdaptedFromVersionID != vID {
			t.Errorf("post %d piece = %+v, base %v; want in the original's set made from %s", i, p.Piece, p.AdaptedFromVersionID, vID)
		}
		if p.Title != "Launch" || p.Status != models.PostStatusDraft || p.ScheduledAt != nil {
			t.Errorf("post %d = title %q, status %s, at %v", i, p.Title, p.Status, p.ScheduledAt)
		}
	}
	if res.Posts[0].Content != "Written for "+piecetest.Threads || res.Posts[4].Content != "The launch post" {
		t.Errorf("contents = %q, %q", res.Posts[0].Content, res.Posts[4].Content)
	}

	// Again from an adaptation: the source is the original, and every
	// account already in the set is refused.
	res2, err := h.svc.Adapt(h.Ctx, res.Posts[0].ID, adapt.Input{Targets: targets(piecetest.Threads, xPlatform), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, Actor: "user-1"})
	refusal(t, err, adapt.CodeAccountInPiece)
	if res2 != nil {
		t.Errorf("result = %+v", res2)
	}
}

func TestAdaptListsFailuresAndGoesOn(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	other := h.Post(t, piecetest.Opts{Platform: piecetest.Threads})
	h.Link(t, orig.ID, other.ID)
	h.writer.fail = map[string]error{"zBU1zqVICGfk": errors.New("model down")}
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads, xPlatform, "zBU1zqVICGfk"), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Posts) != 1 || res.Posts[0].PlatformID != xPlatform {
		t.Fatalf("posts = %+v", res.Posts)
	}
	got := map[string]string{}
	for _, f := range res.Failed {
		got[f.Target.PlatformID] = f.Code
	}
	if got[piecetest.Threads] != adapt.CodeAccountInPiece || got["zBU1zqVICGfk"] != adapt.CodeWriterFailed {
		t.Errorf("failed = %v", got)
	}
}

func TestAdaptSpendingLimit(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	limit := &usage.LimitExceededError{}

	// Blocked up front: nothing is written or created.
	h.spend = limit
	_, err := h.svc.Adapt(h.Ctx, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled, Actor: "user-1"})
	if _, ok := errors.AsType[*usage.LimitExceededError](err); !ok {
		t.Fatalf("err = %v, want the limit", err)
	}
	if h.PieceCount(t) != 0 || h.writer.calls.Load() != 0 {
		t.Fatal("a blocked rewrite wrote or created something")
	}
	// Copy costs nothing, so the limit doesn't apply.
	if res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled}); len(res.Posts) != 1 {
		t.Fatalf("copy under the limit = %+v", res)
	}

	// Reached mid-run: the writer refuses the targets still to write.
	h.spend = nil
	h.writer.fail = map[string]error{"zBU1zqVICGfk": limit}
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(xPlatform, "zBU1zqVICGfk"), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Posts) != 1 || len(res.Failed) != 1 || res.Failed[0].Code != adapt.CodeUsageLimit {
		t.Errorf("result = posts %d, failed %+v", len(res.Posts), res.Failed)
	}
}

func TestAdaptTimesOut(t *testing.T) {
	defer adapt.SetTimeouts(50*time.Millisecond, time.Second)()
	h := newHarness(t)
	h.writer.delay = time.Second
	orig := h.Post(t, piecetest.Opts{})
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Failed) != 1 || res.Failed[0].Code != adapt.CodeTimeout {
		t.Errorf("failed = %+v, want a timeout", res.Failed)
	}
}

func TestAdaptCopiesALongPostToXAsAThread(t *testing.T) {
	h := newHarness(t)
	long := strings.Repeat("A sentence that keeps going on and on. ", 20)
	orig := h.Post(t, piecetest.Opts{Content: long})
	dry := h.adapt(t, orig.ID, adapt.Input{Targets: targets(xPlatform), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, DryRun: true})
	if len(dry.Drafts) != 1 || dry.Drafts[0].Target.PostType != models.PostTypeThread || len(dry.Drafts[0].ThreadSegments) < 3 {
		t.Fatalf("dry run = %+v", dry.Drafts)
	}
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(xPlatform), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled})
	p := res.Posts[0]
	if p.PlatformPostType != models.PostTypeThread || len(p.ThreadSegments) != len(dry.Drafts[0].ThreadSegments) {
		t.Errorf("created = %s with %d posts, dry run had %d", p.PlatformPostType, len(p.ThreadSegments), len(dry.Drafts[0].ThreadSegments))
	}
	if h.writer.calls.Load() != 0 {
		t.Error("copy mode called the writer")
	}
}

func TestAdaptDryRunCreatesNothing(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	for _, mode := range []string{adapt.ModeCopy, adapt.ModeRewrite} {
		res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads, xPlatform), Mode: mode, Schedule: adapt.ScheduleUnscheduled, DryRun: true})
		if len(res.Drafts) != 2 || len(res.Posts) != 0 {
			t.Fatalf("%s dry run = %+v", mode, res)
		}
	}
	if h.writer.calls.Load() != 2 {
		t.Errorf("%d writer calls, want 2 (the rewrite dry run only)", h.writer.calls.Load())
	}
	versions, err := repository.NewPostVersionRepository(h.DB).ListByPostID(h.Ctx, orig.ID)
	if err != nil {
		t.Fatal(err)
	}
	if h.PieceCount(t) != 0 || len(versions) != 0 {
		t.Errorf("a dry run left %d sets and %d versions", h.PieceCount(t), len(versions))
	}
	var n int
	if err := h.DB.NewSelect().Model((*models.Post)(nil)).ColumnExpr("count(*)").Scan(h.Ctx, &n); err != nil || n != 1 {
		t.Errorf("%d posts after dry runs, want 1", n)
	}
}

func TestAdaptCreatesTheGivenDrafts(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	res := h.adapt(t, orig.ID, adapt.Input{Drafts: []adapt.Draft{
		{Target: adapt.Target{PlatformID: piecetest.Threads}, Content: "Exactly this", ScheduledAt: piecetest.At(20, 9)},
		{Target: adapt.Target{PlatformID: xPlatform}, Content: "And this"},
	}})
	if len(res.Posts) != 2 || h.writer.calls.Load() != 0 {
		t.Fatalf("posts %d, writer calls %d", len(res.Posts), h.writer.calls.Load())
	}
	if p := res.Posts[0]; p.Content != "Exactly this" || p.ScheduledAt == nil || !p.ScheduledAt.Equal(*piecetest.At(20, 9)) {
		t.Errorf("first = %q at %v", p.Content, p.ScheduledAt)
	}
	if p := res.Posts[1]; p.Content != "And this" || p.ScheduledAt != nil {
		t.Errorf("second = %q at %v", p.Content, p.ScheduledAt)
	}
}

// Drafts written from an original are created only while it is still the
// set's original and holds the text they were written from.
func TestAdaptDraftsBoundToTheirOriginal(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{Content: "Written from this"})
	other := h.Post(t, piecetest.Opts{Platform: xPlatform})
	h.Link(t, orig.ID, other.ID)
	drafts := []adapt.Draft{{Target: adapt.Target{PlatformID: piecetest.Threads}, Content: "For Threads"}}
	_, err := h.svc.Adapt(h.Ctx, other.ID, adapt.Input{Drafts: drafts, Actor: "user-1", Original: other.ID})
	refusal(t, err, adapt.CodeSourceChanged)
	_, err = h.svc.Adapt(h.Ctx, orig.ID, adapt.Input{Drafts: drafts, Actor: "user-1", Original: orig.ID, OriginalDigest: piece.TextDigest("An older text")})
	refusal(t, err, adapt.CodeSourceChanged)
	if _, members := h.Members(t, orig.ID); len(members) != 2 {
		t.Fatalf("a refused request created %v", members)
	}
	res := h.adapt(t, other.ID, adapt.Input{Drafts: drafts, Original: orig.ID, OriginalDigest: piece.TextDigest("Written from this")})
	if len(res.Posts) != 1 {
		t.Fatalf("result = %+v", res)
	}
}

func TestAdaptSchedules(t *testing.T) {
	h := newHarness(t)
	h.svc.SetNow(func() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) })
	// Campaign c1 is in Kyiv; it publishes at 09:00 every day with no spread.
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	if _, err := h.DB.ExecContext(h.Ctx, `UPDATE campaigns SET publishing_time = '12:30', spread_minutes = 0, publishing_days = '["mon","tue","wed","thu","fri"]', end_date = '2026-12-16' WHERE id = 'c1'`); err != nil {
		t.Fatal(err)
	}
	h.account(t, "acc-x-2", "twitter")
	// Thursday 10 December, 10:00 Kyiv.
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, kyiv)
	orig := h.Post(t, piecetest.Opts{Scheduled: &at})
	res := h.adapt(t, orig.ID, adapt.Input{
		Targets: []adapt.Target{{PlatformID: piecetest.Threads}, {PlatformID: xPlatform}, {PlatformID: xPlatform, SocialAccountID: "acc-x-2"}, {PlatformID: "zBU1zqVICGfk"}, {PlatformID: "rzgpTkARLH0L"}},
		Mode:    adapt.ModeCopy, Schedule: adapt.ScheduleSpread, DryRun: true,
	})
	want := []*time.Time{
		new(time.Date(2026, 12, 11, 12, 30, 0, 0, kyiv)), // Threads: Fri 11
		new(time.Date(2026, 12, 14, 12, 30, 0, 0, kyiv)), // X: Mon 14 (weekend skipped)
		new(time.Date(2026, 12, 14, 12, 30, 0, 0, kyiv)), // X's second account: the same day
		new(time.Date(2026, 12, 15, 12, 30, 0, 0, kyiv)), // Facebook: Tue 15
		new(time.Date(2026, 12, 16, 12, 30, 0, 0, kyiv)), // Instagram: Wed 16, the last day
	}
	for i, d := range res.Drafts {
		if d.ScheduledAt == nil || !d.ScheduledAt.Equal(*want[i]) {
			t.Errorf("draft %d at %v, want %v", i, d.ScheduledAt, want[i])
		}
	}
	// A sixth platform would fall past the campaign's end: no date.
	res = h.adapt(t, orig.ID, adapt.Input{
		Targets: targets(piecetest.Threads, xPlatform, "zBU1zqVICGfk", "rzgpTkARLH0L", "8S8bWQTG6qD"),
		Mode:    adapt.ModeCopy, Schedule: adapt.ScheduleSpread, DryRun: true,
	})
	if last := res.Drafts[4]; last.ScheduledAt != nil {
		t.Errorf("past the end = %v, want none", last.ScheduledAt)
	}
	// same_time and unscheduled.
	res = h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleSameTime, DryRun: true})
	if d := res.Drafts[0]; d.ScheduledAt == nil || !d.ScheduledAt.Equal(at) {
		t.Errorf("same_time = %v", d.ScheduledAt)
	}
	res = h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, DryRun: true})
	if d := res.Drafts[0]; d.ScheduledAt != nil {
		t.Errorf("unscheduled = %v", d.ScheduledAt)
	}

	// An original in the past spreads from today; an undated one gives no dates.
	past := time.Date(2026, 11, 2, 10, 0, 0, 0, kyiv)
	old := h.Post(t, piecetest.Opts{Scheduled: &past})
	res = h.adapt(t, old.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleSpread, DryRun: true})
	if d := res.Drafts[0]; d.ScheduledAt == nil || !d.ScheduledAt.Equal(time.Date(2026, 12, 2, 12, 30, 0, 0, kyiv)) {
		t.Errorf("past original spread to %v, want Wed 2 Dec", d.ScheduledAt)
	}
	undated := h.Post(t, piecetest.Opts{})
	for _, sched := range []string{adapt.ScheduleSpread, adapt.ScheduleSameTime} {
		res = h.adapt(t, undated.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: sched, DryRun: true})
		if d := res.Drafts[0]; d.ScheduledAt != nil {
			t.Errorf("%s of an undated original = %v", sched, d.ScheduledAt)
		}
	}
}

// Two adapts for one account at once: one is made, the other is told the
// account is in the set.
func TestConcurrentAdaptsForOneAccount(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	var wg sync.WaitGroup
	results := make([]*adapt.Result, 2)
	for i := range results {
		wg.Go(func() {
			results[i] = h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled})
		})
	}
	wg.Wait()
	made, refused := 0, 0
	for _, r := range results {
		made += len(r.Posts)
		if len(r.Failed) == 1 && r.Failed[0].Code == adapt.CodeAccountInPiece {
			refused++
		}
	}
	if made != 1 || refused != 1 {
		t.Errorf("made %d, refused %d; want 1 and 1", made, refused)
	}
}

// A plain linked clone may still share an account with the set.
func TestLinkedCloneMayShareAnAccount(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{})
	cloneSvc := clone.New(h.DB, h.Posts, repository.NewPostVersionRepository(h.DB), repository.NewPostAttachmentRepository(h.DB),
		repository.NewPlatformRepository(h.DB), h.Logs, nil, nil).WithPieces(h.Svc)
	opts := clone.DefaultOptions("user-1", clone.TriggerAPI)
	opts.Link = true
	for range 2 {
		if _, err := cloneSvc.Clone(h.Ctx, orig.ID, opts); err != nil {
			t.Fatalf("linked clone on the original's account: %v", err)
		}
	}
	if _, members := h.Members(t, orig.ID); !slices.Equal(members[:1], []string{orig.ID}) || len(members) != 3 {
		t.Errorf("members = %v", members)
	}
}

// A copy is made only while the original still holds the text its base
// records; one changed meanwhile is source_changed, and a set made for the
// request that nothing joined is gone again.
func TestAdaptPinsEveryCopyToItsBase(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{Content: "As snapshotted"})
	h.svc.SetBeforeCreate(func() {
		if _, err := h.DB.ExecContext(h.Ctx, `UPDATE posts SET content = 'Edited meanwhile' WHERE id = ?`, orig.ID); err != nil {
			t.Error(err)
		}
	})
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Posts) != 0 || len(res.Failed) != 1 || res.Failed[0].Code != adapt.CodeSourceChanged {
		t.Fatalf("result = posts %d, failed %+v; want source_changed", len(res.Posts), res.Failed)
	}
	if p := h.Get(t, orig.ID); p.PieceID != nil || h.PieceCount(t) != 0 {
		t.Errorf("the set made for the request is left: %v, %d sets", p.PieceID, h.PieceCount(t))
	}
}

// A request whose every copy failed leaves no set of one behind; a set that
// existed before stays.
func TestFailedAdaptLeavesNoNewSet(t *testing.T) {
	h := newHarness(t)
	h.writer.fail = map[string]error{piecetest.Threads: errors.New("model down")}
	orig := h.Post(t, piecetest.Opts{})
	res := h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Failed) != 1 || h.PieceCount(t) != 0 || h.Get(t, orig.ID).PieceID != nil {
		t.Fatalf("failed %+v, %d sets", res.Failed, h.PieceCount(t))
	}
	other := h.Post(t, piecetest.Opts{Platform: xPlatform})
	h.Link(t, orig.ID, other.ID)
	h.adapt(t, orig.ID, adapt.Input{Targets: targets(piecetest.Threads), Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled})
	if _, members := h.Members(t, orig.ID); len(members) != 2 {
		t.Errorf("the existing set = %v", members)
	}
}

// A rewrite whose targets are all on the original's own platform copies them
// for free: it needs neither a writer nor credits.
func TestAdaptRewriteOnTheOwnPlatformIsFree(t *testing.T) {
	h := newHarness(t)
	h.svc.WithWriterCheck(func() bool { return false })
	h.spend = &usage.LimitExceededError{}
	h.account(t, "acc-li-2", "linkedin")
	orig := h.Post(t, piecetest.Opts{})
	res := h.adapt(t, orig.ID, adapt.Input{
		Targets: []adapt.Target{{PlatformID: piecetest.LinkedIn, SocialAccountID: "acc-li-2"}},
		Mode:    adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled,
	})
	if len(res.Posts) != 1 || h.writer.calls.Load() != 0 {
		t.Fatalf("posts %d, writer calls %d", len(res.Posts), h.writer.calls.Load())
	}
}

// Failures and posts come back in request order, and each post shows the
// whole set as it ended up.
func TestAdaptResultsInRequestOrder(t *testing.T) {
	h := newHarness(t)
	h.writer.fail = map[string]error{xPlatform: errors.New("model down")}
	orig := h.Post(t, piecetest.Opts{})
	inSet := h.Post(t, piecetest.Opts{Platform: "zBU1zqVICGfk"})
	h.Link(t, orig.ID, inSet.ID)
	res := h.adapt(t, orig.ID, adapt.Input{
		Targets: targets(xPlatform, "zBU1zqVICGfk", piecetest.Threads, "rzgpTkARLH0L"),
		Mode:    adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled,
	})
	if len(res.Failed) != 2 || res.Failed[0].Target.PlatformID != xPlatform || res.Failed[1].Target.PlatformID != "zBU1zqVICGfk" {
		t.Fatalf("failed = %+v, want X then Facebook", res.Failed)
	}
	if len(res.Posts) != 2 || res.Posts[0].PlatformID != piecetest.Threads || res.Posts[1].PlatformID != "rzgpTkARLH0L" {
		t.Fatalf("posts = %d", len(res.Posts))
	}
	for _, p := range res.Posts {
		if p.Piece == nil || p.Piece.Size != 4 {
			t.Errorf("post %s shows a set of %v, want all 4", p.ID, p.Piece)
		}
	}
}

// capResolver gives the workspace a plan capped at limit posts.
type capResolver struct{ limit float64 }

func (c capResolver) ResolveCurrent(context.Context, string) (*entitlements.Resolution, error) {
	return &entitlements.Resolution{Entitlements: []entitlements.EntitlementValue{
		{Feature: entitlements.Feature{Key: "posts_total"}, Value: c.limit},
	}}, nil
}

// A create needs room on the plan for all its drafts, deleted posts
// counting; a dry run creates nothing and isn't held to it.
func TestAdaptHeldToThePostsCap(t *testing.T) {
	h := newHarness(t)
	h.svc.WithLimiter(entitlements.NewLimiter(capResolver{limit: 3}, nil, entitlements.ModeEnforce).
		Register("posts_total", entitlements.CounterFunc(h.Posts.CountCreated)))
	orig := h.Post(t, piecetest.Opts{})
	three := targets(piecetest.Threads, xPlatform, "zBU1zqVICGfk")

	_, err := h.svc.Adapt(h.Ctx, orig.ID, adapt.Input{Targets: three, Mode: adapt.ModeRewrite, Schedule: adapt.ScheduleUnscheduled, Actor: "user-1"})
	qe, ok := errors.AsType[*entitlements.QuotaExceededError](err)
	if !ok || qe.Key != "posts_total" || qe.Limit != 3 || qe.Current != 1 {
		t.Fatalf("err = %v, want posts_total limit 3 current 1", err)
	}
	if h.PieceCount(t) != 0 || h.writer.calls.Load() != 0 {
		t.Fatalf("a create over the cap left %d sets, %d writer calls", h.PieceCount(t), h.writer.calls.Load())
	}

	if res := h.adapt(t, orig.ID, adapt.Input{Targets: three, Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, DryRun: true}); len(res.Drafts) != 3 {
		t.Fatalf("dry run = %+v", res)
	}

	res := h.adapt(t, orig.ID, adapt.Input{Targets: three[:2], Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled})
	if len(res.Posts) != 2 {
		t.Fatalf("a create within the cap made %d posts", len(res.Posts))
	}
	// The plan's posts so far stay used up after one is deleted.
	if _, err := h.Posts.Delete(h.Ctx, res.Posts[0].ID); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Adapt(h.Ctx, orig.ID, adapt.Input{Targets: three[2:], Mode: adapt.ModeCopy, Schedule: adapt.ScheduleUnscheduled, Actor: "user-1"})
	if qe, ok := errors.AsType[*entitlements.QuotaExceededError](err); !ok || qe.Current != 3 {
		t.Fatalf("after a delete, err = %v, want current 3", err)
	}
}
