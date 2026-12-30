package drift_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

type harness struct {
	*piecetest.Fixture
	drift *drift.Service
	upd   *update.Service
	// carried are the changes the fake carrier was given.
	carried []textdiff.Change
}

func newHarness(t *testing.T) *harness {
	f := piecetest.New(t)
	h := &harness{Fixture: f, upd: &update.Service{DB: f.DB, Detacher: f.Svc, Posts: f.Posts, Logs: f.Logs}}
	h.drift = drift.New(f.DB, repository.NewPlatformRepository(f.DB)).
		WithCarrier(func(_ context.Context, _ string, changes []textdiff.Change) (string, error) {
			h.carried = changes
			return "Adapted:\nnew middle\nend", nil
		})
	h.upd.CaughtUp = h.drift
	return h
}

// edit saves post id's body as the editor's autosave does: a plain PUT that
// adds no version.
func (h *harness) edit(t *testing.T, id, content string) {
	t.Helper()
	p := h.Get(t, id)
	p.Content = content
	if err := h.Posts.Update(h.Ctx, p); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) behind(t *testing.T, id string) bool {
	t.Helper()
	p := h.Get(t, id)
	if p.BehindOriginal != (p.OriginalChangedAt != nil) {
		t.Fatalf("%s behind = %v but original_changed_at = %v", id, p.BehindOriginal, p.OriginalChangedAt)
	}
	return p.BehindOriginal
}

// set makes an original and an adaptation linked to it.
func (h *harness) set(t *testing.T, adaptation piecetest.Opts) (orig, a *models.Post) {
	t.Helper()
	orig = h.Post(t, piecetest.Opts{Content: "start\nmiddle\nend"})
	a = h.Post(t, adaptation)
	h.Link(t, orig.ID, a.ID)
	return orig, a
}

func TestBehindOnReads(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	scheduled := h.Post(t, piecetest.Opts{Status: models.PostStatusScheduled})
	published := h.Post(t, piecetest.Opts{Status: models.PostStatusPublished})
	h.Link(t, orig.ID, scheduled.ID, published.ID)
	if h.behind(t, a.ID) {
		t.Fatal("a fresh adaptation is behind")
	}

	// A plain save of the original's body puts its adaptations behind, a
	// scheduled one too, but never the original or a published one.
	h.edit(t, orig.ID, "start\nnew middle\nend")
	if !h.behind(t, a.ID) || !h.behind(t, scheduled.ID) {
		t.Error("adaptations of a changed original aren't behind")
	}
	if h.behind(t, orig.ID) || h.behind(t, published.ID) {
		t.Error("the original or a published adaptation is behind")
	}
	// Changing it back puts them in step again.
	h.edit(t, orig.ID, "start\nmiddle\nend")
	if h.behind(t, a.ID) {
		t.Error("a reverted change is still behind")
	}
	// A title or date change is no change of the text.
	p := h.Get(t, orig.ID)
	p.Title, p.ScheduledAt = "New title", piecetest.At(20, 9)
	if err := h.Posts.Update(h.Ctx, p); err != nil {
		t.Fatal(err)
	}
	if h.behind(t, a.ID) {
		t.Error("a title or date change put the adaptation behind")
	}
	// A post with no base (backfilled from an old clone) is not tracked.
	if _, err := h.DB.ExecContext(h.Ctx, `UPDATE posts SET adapted_from_version_id = NULL WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	h.edit(t, orig.ID, "changed again")
	if h.behind(t, a.ID) {
		t.Error("an untracked adaptation is behind")
	}
}

func TestDiffAndKeep(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	if _, err := h.drift.Diff(h.Ctx, a.ID); !errors.Is(err, drift.ErrNotBehind) {
		t.Fatalf("diff in step = %v", err)
	}
	from := h.Version(t, a.ID)
	h.edit(t, orig.ID, "start\nnew middle\nend")

	d, err := h.drift.Diff(h.Ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.FromVersionID != from || d.ToVersionID != nil || len(d.Changes) != 1 ||
		!slices.Equal(d.Changes[0].Before, []string{"middle"}) || !slices.Equal(d.Changes[0].After, []string{"new middle"}) {
		t.Fatalf("diff = %+v", d)
	}
	// Once a version holds the original's text, the diff names it.
	v := &models.PostVersion{PostID: orig.ID, Content: "start\nnew middle\nend", Note: "saved", Creator: models.PostVersionCreatorUser}
	if v.ID, err = models.NewID(); err != nil {
		t.Fatal(err)
	}
	if err := repository.NewPostVersionRepository(h.DB).CreateNext(h.Ctx, v); err != nil {
		t.Fatal(err)
	}
	if d, err := h.drift.Diff(h.Ctx, a.ID); err != nil || d.ToVersionID == nil || *d.ToVersionID != v.ID {
		t.Fatalf("diff to = %+v, %v; want %s", d, err, v.ID)
	}

	// Keep: in step without touching the text; once in step, a second keep
	// is refused and changes nothing.
	if err := h.drift.Keep(h.Ctx, a.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	if err := h.drift.Keep(h.Ctx, a.ID, "user-1"); !errors.Is(err, drift.ErrNotBehind) {
		t.Errorf("keep in step = %v", err)
	}
	if h.behind(t, a.ID) || h.Version(t, a.ID) != v.ID || h.Get(t, a.ID).Content != a.Content {
		t.Errorf("after keep: behind %v, base %s, content %q", h.behind(t, a.ID), h.Version(t, a.ID), h.Get(t, a.ID).Content)
	}
	// An untracked adaptation is never behind, so it isn't kept either.
	if _, err := h.DB.ExecContext(h.Ctx, `UPDATE posts SET adapted_from_version_id = NULL WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	h.edit(t, orig.ID, "changed again")
	if err := h.drift.Keep(h.Ctx, a.ID, "user-1"); !errors.Is(err, drift.ErrNotBehind) {
		t.Errorf("keep of an untracked adaptation = %v", err)
	}
	if err := h.drift.Keep(h.Ctx, orig.ID, "user-1"); !errors.Is(err, drift.ErrIsOriginal) {
		t.Errorf("keep of the original = %v", err)
	}
	lone := h.Post(t, piecetest.Opts{})
	if err := h.drift.Keep(h.Ctx, lone.ID, "user-1"); !errors.Is(err, drift.ErrNotInPiece) {
		t.Errorf("keep of a post in no set = %v", err)
	}
	pub := h.Post(t, piecetest.Opts{Status: models.PostStatusPublished})
	h.Link(t, orig.ID, pub.ID)
	if err := h.drift.Keep(h.Ctx, pub.ID, "user-1"); !errors.Is(err, drift.ErrPublished) {
		t.Errorf("keep of a published post = %v", err)
	}
}

// The diff names the member whose write last changed the original's text,
// not whoever last touched the post, and places each run in a paragraph.
func TestDiffAuthorAndParagraphs(t *testing.T) {
	h := newHarness(t)
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc-2', 'm@x.test', 'x', 'Marta'), ('acc-3', 'b@x.test', 'x', 'Bohdan'), ('acc-4', 'z@x.test', 'x', 'Zoe')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES
			('user-2', 'Marta Kovalenko', 'm@x.test', 'default', 'acc-2'), ('user-3', '', 'b@x.test', 'default', 'acc-3'),
			('user-other', 'Zoe', 'z@x.test', '` + piecetest.OtherTenant + `', 'acc-4')`,
	} {
		if _, err := h.DB.ExecContext(h.Ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	marta, bohdan := logging.WithUserID(h.Ctx, "user-2"), logging.WithUserID(h.Ctx, "user-3")
	orig := h.Post(t, piecetest.Opts{Content: "Hook\n\nOne.\n\nCTA"})
	a := h.Post(t, piecetest.Opts{})
	h.Link(t, orig.ID, a.ID)
	save := func(ctx context.Context, change func(p *models.Post)) {
		t.Helper()
		p := h.Get(t, orig.ID)
		change(p)
		if err := h.Posts.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	diff := func() *drift.Diff {
		t.Helper()
		d, err := h.drift.Diff(h.Ctx, a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	author := func(d *drift.Diff) string {
		if d.ChangedBy == nil {
			return "<nil>"
		}
		return d.ChangedBy.UserID + ":" + d.ChangedBy.Name
	}
	paragraphs := func(d *drift.Diff) []int {
		out := make([]int, len(d.Changes))
		for i, c := range d.Changes {
			if c.Paragraph != nil {
				out[i] = *c.Paragraph
			}
		}
		return out
	}

	// Marta adds a second paragraph by autosave.
	save(marta, func(p *models.Post) { p.Content = "Hook\n\nWhy now.\n\nOne.\n\nCTA" })
	d := diff()
	if author(d) != "user-2:Marta Kovalenko" || !slices.Equal(paragraphs(d), []int{2}) || !slices.Contains(d.Changes[0].After, "Why now.") {
		t.Fatalf("after Marta's paragraph: by %s, paragraphs %v, %+v", author(d), paragraphs(d), d.Changes)
	}
	// Bohdan reschedules and retitles it: the text is still Marta's.
	save(bohdan, func(p *models.Post) { p.Title, p.ScheduledAt = "Retitled", piecetest.At(20, 9) })
	if d := diff(); author(d) != "user-2:Marta Kovalenko" {
		t.Errorf("after Bohdan's reschedule: by %s", author(d))
	}
	// Bohdan rewrites the hook, one run with the paragraph after it, and
	// drops the call to action, a removal placed nowhere; a member with no
	// name reads by email.
	save(bohdan, func(p *models.Post) { p.Content = "Hook!\n\nWhy now.\n\nOne." })
	d = diff()
	if author(d) != "user-3:b@x.test" || !slices.Equal(paragraphs(d), []int{1, 0}) || len(d.Changes[1].After) != 0 {
		t.Errorf("after Bohdan's rewrite: by %s, paragraphs %v, %+v", author(d), paragraphs(d), d.Changes)
	}
	// A job's write of the text keeps the last member.
	save(h.Ctx, func(p *models.Post) { p.Content = "Hook!\n\nWhy now.\n\nOne!" })
	if d := diff(); author(d) != "user-3:b@x.test" {
		t.Errorf("after a job's write: by %s", author(d))
	}
	// A member removed since, or one of another workspace, is nobody.
	if _, err := h.DB.ExecContext(h.Ctx, `DELETE FROM users WHERE id = 'user-3'`); err != nil {
		t.Fatal(err)
	}
	if d := diff(); d.ChangedBy != nil {
		t.Errorf("a removed member: by %s", author(d))
	}
	save(logging.WithUserID(h.Ctx, "user-other"), func(p *models.Post) { p.Content = "Elsewhere" })
	if d := diff(); d.ChangedBy != nil {
		t.Errorf("another workspace's member: by %s", author(d))
	}
}

// A PUT records the caught-up version with its content, in its transaction;
// any version of the original goes, another post's doesn't.
func TestCaughtUpOnPut(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	first := h.Version(t, a.ID)
	h.edit(t, orig.ID, "start\nnew middle\nend")

	p, err := h.drift.CarryOver(h.Ctx, a.ID, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(h.carried) != 1 || !slices.Equal(h.carried[0].After, []string{"new middle"}) {
		t.Errorf("the carrier was given %+v, want only the change", h.carried)
	}
	if h.Get(t, a.ID).Content != a.Content {
		t.Fatal("carry-over saved the post")
	}

	if err := h.drift.ValidateCaughtUp(h.Ctx, a.ID, h.Version(t, h.Post(t, piecetest.Opts{}).ID)); !errors.Is(err, drift.ErrVersionNotOfOriginal) {
		t.Errorf("another post's version = %v", err)
	}
	if err := h.drift.ValidateCaughtUp(h.Ctx, a.ID, first); err != nil {
		t.Errorf("an earlier version of the original = %v", err)
	}

	put := func(content string, caughtUp *string) error {
		post := h.Get(t, a.ID)
		_, err := h.upd.Update(h.Ctx, update.Input{
			Post: post, Status: post.Status, Apply: func(p *models.Post) { p.Content = content },
			CampaignID: post.CampaignID, PlatformID: post.PlatformID, PlatformPostType: post.PlatformPostType,
			Content: content, CaughtUpToVersionID: caughtUp, Actor: "user-1",
		})
		return err
	}
	if err := put(p.Content, &p.ToVersionID); err != nil {
		t.Fatal(err)
	}
	if h.behind(t, a.ID) || h.Get(t, a.ID).Content != p.Content {
		t.Fatal("saving the carried-over proposal left the post behind")
	}
	// The original changes again: behind again.
	h.edit(t, orig.ID, "again")
	if !h.behind(t, a.ID) {
		t.Error("a change after the carry-over isn't behind")
	}
	// An earlier base goes back (an undo): behind.
	if err := put("undone", &first); err != nil || h.Version(t, a.ID) != first {
		t.Errorf("undo to the first base = %v, base %s", err, h.Version(t, a.ID))
	}
	// A write that fails leaves the base as it was.
	post := h.Get(t, a.ID)
	_, err = h.upd.Update(h.Ctx, update.Input{
		Post: post, Status: models.PostStatusPublished, Apply: func(*models.Post) {},
		CampaignID: post.CampaignID, Content: "x", CaughtUpToVersionID: &p.ToVersionID, Actor: "user-1",
	})
	if err == nil || h.Version(t, a.ID) != first {
		t.Errorf("a refused PUT = %v, base %s; want the base kept", err, h.Version(t, a.ID))
	}
}

// A caught-up version is checked under the set's lock: once the set has a
// new original, a version of the old one is refused, not recorded.
func TestCaughtUpAfterAChangeOfOriginal(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	b := h.Post(t, piecetest.Opts{})
	h.Link(t, orig.ID, b.ID)
	h.edit(t, orig.ID, "start\nnew middle\nend")
	p, err := h.drift.CarryOver(h.Ctx, a.ID, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Svc.MakeOriginal(h.Ctx, b.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	base := h.Version(t, a.ID)
	post := h.Get(t, a.ID)
	_, err = h.upd.Update(h.Ctx, update.Input{
		Post: post, Status: post.Status, Apply: func(p *models.Post) { p.Content = "Carried" },
		CampaignID: post.CampaignID, PlatformID: post.PlatformID, PlatformPostType: post.PlatformPostType,
		Content: "Carried", CaughtUpToVersionID: &p.ToVersionID, Actor: "user-1",
	})
	if !errors.Is(err, drift.ErrVersionNotOfOriginal) {
		t.Fatalf("err = %v, want ErrVersionNotOfOriginal", err)
	}
	if got := h.Get(t, a.ID); got.Content == "Carried" || h.Version(t, a.ID) != base {
		t.Errorf("a refused save wrote content %q, base %s", got.Content, h.Version(t, a.ID))
	}
}

func TestCarryOverRefusals(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	if _, err := h.drift.CarryOver(h.Ctx, a.ID, "user-1"); !errors.Is(err, drift.ErrNotBehind) {
		t.Errorf("in step = %v", err)
	}
	scheduled := h.Post(t, piecetest.Opts{Status: models.PostStatusScheduled})
	published := h.Post(t, piecetest.Opts{Status: models.PostStatusPublished})
	h.Link(t, orig.ID, scheduled.ID, published.ID)
	h.edit(t, orig.ID, "changed")
	if _, err := h.drift.CarryOver(h.Ctx, scheduled.ID, "user-1"); !errors.Is(err, drift.ErrScheduled) {
		t.Errorf("scheduled = %v", err)
	}
	if _, err := h.drift.CarryOver(h.Ctx, published.ID, "user-1"); !errors.Is(err, drift.ErrPublished) {
		t.Errorf("published = %v", err)
	}
	if _, err := drift.New(h.DB, nil).CarryOver(h.Ctx, a.ID, "user-1"); !errors.Is(err, drift.ErrCarrierUnavailable) {
		t.Errorf("without a writer = %v", err)
	}
}

// A thread adaptation's proposal comes with its posts, each within the
// platform's limit.
func TestCarryOverIntoAThread(t *testing.T) {
	h := newHarness(t)
	orig := h.Post(t, piecetest.Opts{Content: "start"})
	thread := h.Post(t, piecetest.Opts{Platform: "81mUCmc2xsKd"})
	if _, err := h.DB.ExecContext(h.Ctx, `UPDATE posts SET platform_post_type = 'thread' WHERE id = ?`, thread.ID); err != nil {
		t.Fatal(err)
	}
	h.Link(t, orig.ID, thread.ID)
	h.edit(t, orig.ID, "changed")
	// The writer keeps the thread's breaks (fitThread repairs them).
	h.drift.WithCarrier(func(context.Context, string, []textdiff.Change) (string, error) {
		return "The first post.\n\n***\n\nThe second post.", nil
	})
	p, err := h.drift.CarryOver(h.Ctx, thread.ID, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(p.ThreadSegments) != 2 || p.ThreadSegments[1].Content != "The second post." {
		t.Fatalf("segments = %+v", p.ThreadSegments)
	}
	for _, s := range p.ThreadSegments {
		if len([]rune(s.Content)) > 280 {
			t.Errorf("a post of %d characters", len([]rune(s.Content)))
		}
	}
}

func TestApplyCarryOver(t *testing.T) {
	h := newHarness(t)
	orig, a := h.set(t, piecetest.Opts{})
	h.edit(t, orig.ID, "start\nnew middle\nend")
	p, err := h.drift.CarryOver(h.Ctx, a.ID, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Base != h.Get(t, a.ID).Content {
		t.Fatalf("the proposal's base = %q", p.Base)
	}
	// An edit made while the change was written is never saved over.
	if _, err := h.drift.ApplyCarryOver(h.Ctx, a.ID, p.Content, p.ToVersionID, piece.TextDigest("an older text"), "user-1"); !errors.Is(err, drift.ErrEditedSince) {
		t.Fatalf("over an edit = %v", err)
	}
	number, err := h.drift.ApplyCarryOver(h.Ctx, a.ID, p.Content, p.ToVersionID, piece.TextDigest(p.Base), "user-1")
	if err != nil {
		t.Fatal(err)
	}
	got := h.Get(t, a.ID)
	_, latest := h.LatestVersion(t, a.ID)
	if got.Content != p.Content || h.behind(t, a.ID) || h.Version(t, a.ID) != p.ToVersionID || latest != p.Content {
		t.Errorf("after apply: content %q, behind %v, base %s, latest version %q", got.Content, h.behind(t, a.ID), h.Version(t, a.ID), latest)
	}
	v, err := repository.NewPostVersionRepository(h.DB).GetLatestByPostID(h.Ctx, a.ID)
	if err != nil || v.Note != models.PostVersionNoteCarriedOver || v.VersionNumber != number {
		t.Errorf("latest version = %+v, %v; apply said %d", v, err, number)
	}
	if _, err := h.drift.ApplyCarryOver(h.Ctx, a.ID, "x", h.Version(t, h.Post(t, piecetest.Opts{}).ID), "", "user-1"); !errors.Is(err, drift.ErrVersionNotOfOriginal) {
		t.Errorf("a foreign version = %v", err)
	}
}

// After a change of original nothing is behind.
func TestRebaseOnAChangeOfOriginal(t *testing.T) {
	h := newHarness(t)
	h.Svc.WithRebase(drift.Rebase)
	orig, a := h.set(t, piecetest.Opts{})
	b := h.Post(t, piecetest.Opts{})
	h.Link(t, orig.ID, b.ID)
	h.edit(t, orig.ID, "changed")
	h.edit(t, a.ID, "a's own text")
	if !h.behind(t, b.ID) {
		t.Fatal("b isn't behind")
	}
	if err := h.Svc.MakeOriginal(h.Ctx, a.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{orig.ID, a.ID, b.ID} {
		if h.behind(t, id) {
			t.Errorf("%s behind after the change of original", id)
		}
	}
}
