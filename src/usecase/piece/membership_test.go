package piece_test

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/piece/piecetest"
)

func TestLinkCreatesASetAndJoinsIt(t *testing.T) {
	f := piecetest.New(t)
	series := "series-1"
	a := f.Post(t, piecetest.Opts{Title: "Launch"})
	b := f.Post(t, piecetest.Opts{Platform: piecetest.Threads})
	c := f.Post(t, piecetest.Opts{})
	d := f.Post(t, piecetest.Opts{})
	if _, err := f.DB.ExecContext(f.Ctx, `INSERT INTO brand_series (id, tenant_id, name, supply) VALUES (?, 'default', 'Weekly', 'self')`, series); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.NewUpdate().Model((*models.Post)(nil)).Set("series_id = ?", series).Where("id = ?", b.ID).Exec(f.Ctx); err != nil {
		t.Fatal(err)
	}

	// A in no set: the link makes A the original of a new set.
	f.Link(t, a.ID, b.ID)
	orig, members := f.Members(t, b.ID)
	if orig != a.ID || !slices.Equal(members, []string{a.ID, b.ID}) {
		t.Fatalf("set = %s %v", orig, members)
	}
	vID, vText := f.LatestVersion(t, a.ID)
	if vText != a.Content || f.Version(t, b.ID) != vID || f.Version(t, a.ID) != "" {
		t.Errorf("b adapted from %q, want %s holding the original's text; a from %q", f.Version(t, b.ID), vID, f.Version(t, a.ID))
	}
	if got := f.Get(t, b.ID); got.SeriesID == nil || *got.SeriesID != series || got.Title != b.Title || got.Content != b.Content {
		t.Errorf("linked post changed: %+v", got)
	}
	if logs := f.Logged(t, b.ID, models.PostLogEventPieceLinked); len(logs) != 1 {
		t.Errorf("b has %d piece_linked logs, want 1", len(logs))
	}
	if got := f.Hub.Changes(); !slices.Equal(got, sorted(a.ID+":linked", b.ID+":linked")) {
		t.Errorf("events = %v", got)
	}

	// Several posts join the existing set at once, from any member.
	f.Link(t, b.ID, c.ID, d.ID)
	if orig, members := f.Members(t, a.ID); orig != a.ID || len(members) != 4 {
		t.Fatalf("set = %s %v", orig, members)
	}
	if f.PieceCount(t) != 1 {
		t.Errorf("%d sets, want 1", f.PieceCount(t))
	}

	// Posts already in the set, and duplicates, change nothing.
	f.Hub.Changes()
	f.Link(t, a.ID, b.ID, c.ID, c.ID)
	if got := f.Hub.Changes(); len(got) != 0 {
		t.Errorf("a link that changes nothing sent %v", got)
	}
}

func TestLinkIsAllOrNothing(t *testing.T) {
	f := piecetest.New(t)
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{})
	c := f.Post(t, piecetest.Opts{Campaign: "c2"})
	other := f.Post(t, piecetest.Opts{})
	x := f.Post(t, piecetest.Opts{})
	theirs := f.Post(t, piecetest.Opts{Campaign: "c-other", Tenant: piecetest.OtherTenant})
	f.Link(t, other.ID, x.ID)
	otherPiece := *f.Get(t, other.ID).PieceID

	for _, tc := range []struct {
		name    string
		id      string
		ids     []string
		want    error
		postID  string
		pieceID string
	}{
		{"one bad post among three", a.ID, []string{b.ID, c.ID, "gone"}, piece.ErrDifferentCampaign, c.ID, ""},
		{"missing", a.ID, []string{"gone", c.ID}, piece.ErrPostNotFound, "gone", ""},
		{"itself", a.ID, []string{b.ID, a.ID}, piece.ErrSamePost, a.ID, ""},
		{"in another set", a.ID, []string{b.ID, x.ID}, piece.ErrInAnotherPiece, x.ID, otherPiece},
		{"another workspace's post", a.ID, []string{theirs.ID}, piece.ErrPostNotFound, theirs.ID, ""},
		{"another workspace's post as the target", theirs.ID, []string{a.ID}, piece.ErrPostNotFound, theirs.ID, ""},
	} {
		err := f.Svc.Link(f.Ctx, tc.id, tc.ids, "user-1")
		e, ok := errors.AsType[*piece.PostError](err)
		if !ok || !errors.Is(err, tc.want) || e.PostID != tc.postID || e.PieceID != tc.pieceID {
			t.Errorf("%s: err = %v (%+v), want %v for %s", tc.name, err, e, tc.want, tc.postID)
		}
	}
	if p := f.Get(t, a.ID); p.PieceID != nil {
		t.Errorf("a refused link left a in set %s", *p.PieceID)
	}
	if p := f.Get(t, b.ID); p.PieceID != nil {
		t.Errorf("a refused link left b in set %s", *p.PieceID)
	}
	if f.PieceCount(t) != 1 {
		t.Errorf("%d sets, want only the other one", f.PieceCount(t))
	}
}

// Two links that put one post into two sets at once: one wins, the other is
// told the post is in another set.
func TestConcurrentLinksOfOnePost(t *testing.T) {
	f := piecetest.New(t)
	for round := range 5 {
		a1 := f.Post(t, piecetest.Opts{})
		a2 := f.Post(t, piecetest.Opts{})
		b := f.Post(t, piecetest.Opts{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, a := range []string{a1.ID, a2.ID} {
			wg.Go(func() { errs[i] = f.Svc.Link(f.Ctx, a, []string{b.ID}, "user-1") })
		}
		wg.Wait()
		ok, conflict := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, piece.ErrInAnotherPiece):
				conflict++
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if ok != 1 || conflict != 1 {
			t.Fatalf("round %d: %d linked, %d refused; want 1 and 1", round, ok, conflict)
		}
	}
}

func TestDetach(t *testing.T) {
	f := piecetest.New(t)
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(10, 9)})
	c := f.Post(t, piecetest.Opts{Scheduled: piecetest.At(5, 9)})
	d := f.Post(t, piecetest.Opts{})
	f.Link(t, a.ID, b.ID, c.ID, d.ID)
	if _, err := f.DB.NewUpdate().Model((*models.Post)(nil)).Set("cloned_from_post_id = ?", a.ID).Where("id = ?", d.ID).Exec(f.Ctx); err != nil {
		t.Fatal(err)
	}
	f.Hub.Changes()

	// An adaptation leaves; the others stay, and it keeps its provenance.
	if err := f.Svc.Detach(f.Ctx, d.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	got := f.Get(t, d.ID)
	if got.PieceID != nil || got.AdaptedFromVersionID != nil || got.ClonedFromPostID == nil || *got.ClonedFromPostID != a.ID {
		t.Fatalf("detached post = piece %v, version %v, cloned from %v", got.PieceID, got.AdaptedFromVersionID, got.ClonedFromPostID)
	}
	if orig, members := f.Members(t, a.ID); orig != a.ID || !slices.Equal(members, []string{c.ID, b.ID, a.ID}) {
		t.Fatalf("set = %s %v", orig, members)
	}
	if logs := f.Logged(t, d.ID, models.PostLogEventPieceDetached); len(logs) != 1 {
		t.Errorf("d has %d piece_detached logs", len(logs))
	}
	if got := f.Hub.Changes(); !slices.Equal(got, sorted(a.ID+":detached", b.ID+":detached", c.ID+":detached", d.ID+":detached")) {
		t.Errorf("events = %v", got)
	}

	// The original leaves: the earliest by date (c, on the 5th) takes over,
	// and every member is brought in step with it.
	if err := f.Svc.Detach(f.Ctx, a.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	orig, members := f.Members(t, b.ID)
	if orig != c.ID || !slices.Equal(members, []string{c.ID, b.ID}) {
		t.Fatalf("set = %s %v", orig, members)
	}
	vID, vText := f.LatestVersion(t, c.ID)
	if vText != c.Content || f.Version(t, b.ID) != vID || f.Version(t, c.ID) != "" {
		t.Errorf("after hand-over b adapted from %q (want %s), c from %q", f.Version(t, b.ID), vID, f.Version(t, c.ID))
	}
	if logs := f.Logged(t, c.ID, models.PostLogEventPieceOriginalSet); len(logs) != 1 {
		t.Errorf("c has %d piece_original_set logs", len(logs))
	}

	// Down to one post, the set dissolves.
	if err := f.Svc.Detach(f.Ctx, b.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{b.ID, c.ID} {
		if p := f.Get(t, id); p.PieceID != nil || p.Piece != nil {
			t.Errorf("%s still in set %v", id, p.PieceID)
		}
	}
	if f.PieceCount(t) != 0 {
		t.Errorf("%d sets left, want none", f.PieceCount(t))
	}
	if logs := f.Logged(t, c.ID, models.PostLogEventPieceDetached); len(logs) != 1 {
		t.Errorf("c has %d piece_detached logs, want the dissolve", len(logs))
	}

	if err := f.Svc.Detach(f.Ctx, b.ID, "user-1"); !errors.Is(err, piece.ErrNotInPiece) {
		t.Errorf("detach of a post in no set = %v, want ErrNotInPiece", err)
	}
	if err := f.Svc.Detach(f.Ctx, "gone", "user-1"); !errors.Is(err, piece.ErrPostNotFound) {
		t.Errorf("detach of a missing post = %v, want ErrPostNotFound", err)
	}
}

func TestMakeOriginal(t *testing.T) {
	f := piecetest.New(t)
	a := f.Post(t, piecetest.Opts{})
	b := f.Post(t, piecetest.Opts{Content: "B's own text"})
	c := f.Post(t, piecetest.Opts{})
	if _, err := f.DB.ExecContext(f.Ctx, `INSERT INTO ideas (id, tenant_id, title, created_by_name) VALUES ('idea-b', 'default', 'B', 'Owner')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.DB.ExecContext(f.Ctx, `INSERT INTO post_ideas (post_id, idea_id, tenant_id) VALUES (?, 'idea-b', 'default')`, b.ID); err != nil {
		t.Fatal(err)
	}
	f.Link(t, a.ID, b.ID, c.ID)
	f.Hub.Changes()

	if err := f.Svc.MakeOriginal(f.Ctx, b.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	if orig, _ := f.Members(t, a.ID); orig != b.ID {
		t.Fatalf("original = %s, want b", orig)
	}
	vID, vText := f.LatestVersion(t, b.ID)
	if vText != "B's own text" || f.Version(t, a.ID) != vID || f.Version(t, c.ID) != vID || f.Version(t, b.ID) != "" {
		t.Errorf("versions a=%q c=%q b=%q, want %s, %s, none", f.Version(t, a.ID), f.Version(t, c.ID), f.Version(t, b.ID), vID, vID)
	}
	var pc models.ContentPiece
	if err := f.DB.NewSelect().Model(&pc).Where("pc.id = ?", *f.Get(t, b.ID).PieceID).Scan(f.Ctx); err != nil {
		t.Fatal(err)
	}
	if pc.IdeaID == nil || *pc.IdeaID != "idea-b" {
		t.Errorf("set idea = %v, want the new original's", pc.IdeaID)
	}
	if got := f.Hub.Changes(); !slices.Equal(got, sorted(a.ID+":original", b.ID+":original", c.ID+":original")) {
		t.Errorf("events = %v", got)
	}
	if got := f.Get(t, b.ID).Content; got != "B's own text" {
		t.Errorf("content changed to %q", got)
	}

	// Already the original: nothing changes.
	if err := f.Svc.MakeOriginal(f.Ctx, b.ID, "user-1"); err != nil {
		t.Fatal(err)
	}
	if got := f.Hub.Changes(); len(got) != 0 {
		t.Errorf("a no-op sent %v", got)
	}
	lone := f.Post(t, piecetest.Opts{})
	if err := f.Svc.MakeOriginal(f.Ctx, lone.ID, "user-1"); !errors.Is(err, piece.ErrNotInPiece) {
		t.Errorf("make original of a post in no set = %v", err)
	}
}

func sorted(s ...string) []string {
	slices.Sort(s)
	return s
}
