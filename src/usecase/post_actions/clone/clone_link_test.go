package clone_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
)

const (
	linkedInPlatform = "AXqWG7U2qnpt"
	threadsPlatform  = "pQ4yxT3SuE57"
)

// recordingHub keeps the events published to it.
type recordingHub struct {
	eventhub.Hub
	mu     sync.Mutex
	events []eventhub.Event
}

func (h *recordingHub) Publish(_ context.Context, ev eventhub.Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, ev)
	return nil
}

// pieceChangedTopics are the topics post.piece_changed went to since the
// last call.
func (h *recordingHub) pieceChangedTopics() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var topics []string
	for _, ev := range h.events {
		if ev.Type == "post.piece_changed" {
			topics = append(topics, ev.Topic)
		}
	}
	h.events = nil
	slices.Sort(topics)
	return topics
}

type linkFixture struct {
	db    *bun.DB
	ctx   context.Context
	posts repository.PostRepository
	svc   *clone.Service
	hub   *recordingHub
}

func newLinkFixture(t *testing.T) *linkFixture {
	t.Helper()
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := tenantctx.With(context.Background(), models.DefaultTenantID)
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('user-1', 'Owner', 'o@x.test', 'default', 'acc')`,
		`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`,
		`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES ('camp-1', 'One', 'launch', 'user-1', 'default')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	posts := repository.NewPostRepository(db)
	hub := &recordingHub{}
	svc := clone.New(db, posts, repository.NewPostVersionRepository(db), repository.NewPostAttachmentRepository(db),
		repository.NewPlatformRepository(db), repository.NewPostLogRepository(db), nil, hub).
		WithPieces(piece.New(db, posts, repository.NewPieceRepository(db)))
	return &linkFixture{db: db, ctx: ctx, posts: posts, svc: svc, hub: hub}
}

func (f *linkFixture) post(t *testing.T, title, content string) *models.Post {
	t.Helper()
	id, err := models.NewID()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := &models.Post{
		ID: id, CampaignID: "camp-1", PlatformID: linkedInPlatform, PlatformPostType: "text-post",
		Title: title, Content: content, MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
		Status: models.PostStatusDraft, CTAType: models.CTATypeNone, CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := f.posts.Create(f.ctx, p); err != nil {
		t.Fatalf("create post: %v", err)
	}
	return p
}

func (f *linkFixture) clone(t *testing.T, sourceID string, link bool) *models.Post {
	t.Helper()
	opts := clone.DefaultOptions("user-1", clone.TriggerAPI)
	opts.TargetPlatformID = threadsPlatform
	opts.Link = link
	res, err := f.svc.Clone(f.ctx, sourceID, opts)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	p, err := f.posts.GetByID(f.ctx, res.Post.ID)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *linkFixture) get(t *testing.T, id string) *models.Post {
	t.Helper()
	p, err := f.posts.GetByID(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *linkFixture) versions(t *testing.T, postID string) []models.PostVersion {
	t.Helper()
	versions, err := repository.NewPostVersionRepository(f.db).ListByPostID(f.ctx, postID)
	if err != nil {
		t.Fatal(err)
	}
	return versions
}

func TestLinkedCloneJoinsTheSourcesSet(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "Spring launch", "The launch post")

	// The first linked copy makes the source the original of a new set. The
	// original has no version yet, so one is snapshotted for the copy.
	first := f.clone(t, orig.ID, true)
	if first.Title != "Spring launch" {
		t.Errorf("linked copy title = %q, want the source's", first.Title)
	}
	if first.Piece == nil || first.Piece.OriginalPostID != orig.ID || first.Piece.Size != 2 || first.Piece.IsOriginal {
		t.Fatalf("copy piece = %+v", first.Piece)
	}
	src := f.get(t, orig.ID)
	if src.Piece == nil || src.Piece.ID != first.Piece.ID || !src.Piece.IsOriginal {
		t.Fatalf("source piece = %+v, want the original of %s", src.Piece, first.Piece.ID)
	}
	vs := f.versions(t, orig.ID)
	if len(vs) != 1 || vs[0].Creator != models.PostVersionCreatorSystem || vs[0].Note != models.PostVersionNoteAdaptationBase ||
		vs[0].Content != "The launch post" || vs[0].CreatedBy != "user-1" {
		t.Fatalf("original versions = %+v, want one adaptation-base snapshot", vs)
	}
	if first.AdaptedFromVersionID == nil || *first.AdaptedFromVersionID != vs[0].ID {
		t.Fatalf("copy adapted_from_version_id = %v, want %s", first.AdaptedFromVersionID, vs[0].ID)
	}
	if got := f.hub.pieceChangedTopics(); !slices.Equal(got, []string{"entity:post:" + orig.ID}) {
		t.Errorf("piece_changed went to %v, want the source", got)
	}

	// A second linked copy joins the same set; the snapshot still holds the
	// original's text, so no new version is saved.
	second := f.clone(t, orig.ID, true)
	if second.Piece == nil || second.Piece.ID != first.Piece.ID || second.Piece.Size != 3 {
		t.Fatalf("second copy piece = %+v", second.Piece)
	}
	if n := len(f.versions(t, orig.ID)); n != 1 {
		t.Errorf("original has %d versions, want 1", n)
	}
	if *second.AdaptedFromVersionID != vs[0].ID {
		t.Errorf("second copy adapted from %s, want %s", *second.AdaptedFromVersionID, vs[0].ID)
	}
	want := []string{"entity:post:" + orig.ID, "entity:post:" + first.ID}
	slices.Sort(want)
	if got := f.hub.pieceChangedTopics(); !slices.Equal(got, want) {
		t.Errorf("piece_changed went to %v, want %v", got, want)
	}

	// The original is edited with a plain save, which adds no version. A
	// linked copy of an adaptation joins the original's set and is made from
	// a fresh snapshot of the original's current text.
	src = f.get(t, orig.ID)
	src.Content = "The launch post, revised"
	if err := f.posts.Update(f.ctx, src); err != nil {
		t.Fatal(err)
	}
	third := f.clone(t, first.ID, true)
	if third.Piece == nil || third.Piece.ID != first.Piece.ID || third.Piece.OriginalPostID != orig.ID || third.Piece.Size != 4 {
		t.Fatalf("copy of an adaptation piece = %+v", third.Piece)
	}
	vs = f.versions(t, orig.ID)
	if len(vs) != 2 || vs[1].Content != "The launch post, revised" || vs[1].Note != models.PostVersionNoteAdaptationBase {
		t.Fatalf("original versions = %+v, want a second snapshot", vs)
	}
	if *third.AdaptedFromVersionID != vs[1].ID {
		t.Errorf("copy of an adaptation adapted from %s, want the original's %s", *third.AdaptedFromVersionID, vs[1].ID)
	}
	if f.versions(t, first.ID)[0].Note == models.PostVersionNoteAdaptationBase {
		t.Error("the adaptation itself was snapshotted")
	}
}

// A version the user saved that holds the original's text is the one a copy
// records; none is added.
func TestLinkedCloneUsesAMatchingLatestVersion(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "T", "Saved text")
	saved := &models.PostVersion{PostID: orig.ID, Content: "Saved text", Note: "mine", Creator: models.PostVersionCreatorUser}
	var err error
	if saved.ID, err = models.NewID(); err != nil {
		t.Fatal(err)
	}
	if err := repository.NewPostVersionRepository(f.db).CreateNext(f.ctx, saved); err != nil {
		t.Fatal(err)
	}
	copied := f.clone(t, orig.ID, true)
	if copied.AdaptedFromVersionID == nil || *copied.AdaptedFromVersionID != saved.ID {
		t.Errorf("adapted from %v, want the saved version %s", copied.AdaptedFromVersionID, saved.ID)
	}
	if n := len(f.versions(t, orig.ID)); n != 1 {
		t.Errorf("original has %d versions, want 1", n)
	}
}

// Without link a copy is made as before: in no set, marked with its platform.
func TestUnlinkedCloneIsInNoSet(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "Spring launch", "Body")
	copied := f.clone(t, orig.ID, false)
	if copied.Piece != nil || copied.AdaptedFromVersionID != nil {
		t.Errorf("copy piece = %+v, adapted from %v; want none", copied.Piece, copied.AdaptedFromVersionID)
	}
	if !strings.HasSuffix(copied.Title, "(Threads)") {
		t.Errorf("copy title = %q, want the platform suffix", copied.Title)
	}
	if src := f.get(t, orig.ID); src.Piece != nil || src.PieceID != nil {
		t.Errorf("source piece = %+v", src.Piece)
	}
	if n := len(f.versions(t, orig.ID)); n != 0 {
		t.Errorf("original has %d versions, want none", n)
	}
	if got := f.hub.pieceChangedTopics(); len(got) != 0 {
		t.Errorf("piece_changed went to %v, want nowhere", got)
	}
}

// Two linked copies of a post in no set, made at once, end in one set.
func TestConcurrentLinkedClonesMakeOneSet(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "T", "Body")

	var wg sync.WaitGroup
	errs := make([]error, 4)
	ids := make([]string, 4)
	for i := range errs {
		wg.Go(func() {
			opts := clone.DefaultOptions("user-1", clone.TriggerAPI)
			opts.Link = true
			res, err := f.svc.Clone(f.ctx, orig.ID, opts)
			errs[i] = err
			if err == nil {
				ids[i] = res.Post.ID
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("clone %d: %v", i, err)
		}
	}
	var sets []string
	if err := f.db.NewSelect().Model((*models.ContentPiece)(nil)).Column("pc.id").Where("pc.original_post_id = ?", orig.ID).Scan(f.ctx, &sets); err != nil {
		t.Fatal(err)
	}
	if len(sets) != 1 {
		t.Fatalf("%d sets for one original, want 1", len(sets))
	}
	for _, id := range ids {
		if p := f.get(t, id); p.Piece == nil || p.Piece.ID != sets[0] || p.Piece.Size != 5 {
			t.Errorf("copy %s piece = %+v, want %s of 5", id, p.Piece, sets[0])
		}
	}
	if n := len(f.versions(t, orig.ID)); n != 1 {
		t.Errorf("original has %d versions, want 1", n)
	}
}

// staleOnce serves the source as it was before an edit on the first read, as
// if the edit landed while the copy was being built.
type staleOnce struct {
	repository.PostRepository
	mu     sync.Mutex
	served bool
	reads  int
}

func (r *staleOnce) GetByID(ctx context.Context, id string) (*models.Post, error) {
	p, err := r.PostRepository.GetByID(ctx, id)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if err == nil && !r.served {
		r.served = true
		p.Content = "Before the edit"
	}
	return p, err
}

// A linked copy built from a source that changed meanwhile is built again
// from the source as it is now, so its text and its recorded version agree.
func TestLinkedCloneOfAChangedSourceIsBuiltAgain(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "T", "After the edit")
	stale := &staleOnce{PostRepository: f.posts}
	svc := clone.New(f.db, stale, repository.NewPostVersionRepository(f.db), repository.NewPostAttachmentRepository(f.db),
		repository.NewPlatformRepository(f.db), repository.NewPostLogRepository(f.db), nil, nil).
		WithPieces(piece.New(f.db, f.posts, repository.NewPieceRepository(f.db)))

	opts := clone.DefaultOptions("user-1", clone.TriggerAPI)
	opts.Link = true
	res, err := svc.Clone(f.ctx, orig.ID, opts)
	if err != nil {
		t.Fatalf("clone: %v", err)
	}
	if stale.reads != 2 {
		t.Errorf("source read %d times, want 2", stale.reads)
	}
	copied := f.get(t, res.Post.ID)
	vs := f.versions(t, orig.ID)
	if copied.Content != "After the edit" || len(vs) != 1 || vs[0].Content != "After the edit" ||
		copied.AdaptedFromVersionID == nil || *copied.AdaptedFromVersionID != vs[0].ID {
		t.Fatalf("copy %q adapted from %v; original versions %+v", copied.Content, copied.AdaptedFromVersionID, vs)
	}
	if n := len(f.versions(t, copied.ID)); n != 1 {
		t.Errorf("copy has %d versions, want its first only", n)
	}
}

// An override written from text the source no longer holds (the post was saved
// while the assistant's writer adapted it) is refused, not built again: the
// override would stay an adaptation of the old text.
func TestLinkedCloneRefusesAnOverrideOfOldText(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "T", "Saved while the writer ran")
	counting := &staleOnce{PostRepository: f.posts, served: true}
	svc := clone.New(f.db, counting, repository.NewPostVersionRepository(f.db), repository.NewPostAttachmentRepository(f.db),
		repository.NewPlatformRepository(f.db), repository.NewPostLogRepository(f.db), nil, nil).
		WithPieces(piece.New(f.db, f.posts, repository.NewPieceRepository(f.db)))

	opts := clone.DefaultOptions("user-1", clone.TriggerAssistant)
	opts.Link = true
	opts.ContentOverride = new("Adapted from the old text")
	opts.SourceContent = new("The text the writer read")
	if _, err := svc.Clone(f.ctx, orig.ID, opts); !errors.Is(err, piece.ErrSourceChanged) {
		t.Fatalf("err = %v, want ErrSourceChanged", err)
	}
	if counting.reads != 1 {
		t.Errorf("source read %d times, want 1 (no retry)", counting.reads)
	}
	if p := f.get(t, orig.ID); p.PieceID != nil {
		t.Errorf("a refused copy left the source in set %s", *p.PieceID)
	}
	var copies []string
	if err := f.db.NewSelect().Model((*models.Post)(nil)).Column("po.id").Where("po.cloned_from_post_id = ?", orig.ID).Scan(f.ctx, &copies); err != nil {
		t.Fatal(err)
	}
	if len(copies) != 0 {
		t.Errorf("%d copies made, want none", len(copies))
	}

	opts.SourceContent = new("Saved while the writer ran")
	res, err := svc.Clone(f.ctx, orig.ID, opts)
	if err != nil {
		t.Fatalf("clone from the current text: %v", err)
	}
	if p := f.get(t, res.Post.ID); p.Piece == nil || p.Content != "Adapted from the old text" {
		t.Errorf("copy piece = %+v, content %q", p.Piece, p.Content)
	}
}

// A copy refuses to join a set when its source no longer matches what it was
// built from.
func TestJoinForCloneRefusesAChangedSource(t *testing.T) {
	f := newLinkFixture(t)
	orig := f.post(t, "T", "Body")
	pieces := piece.New(f.db, f.posts, repository.NewPieceRepository(f.db))
	for name, change := range map[string]func(p *models.Post){
		"text":     func(p *models.Post) { p.Content = "Older body" },
		"campaign": func(p *models.Post) { p.CampaignID = "camp-elsewhere" },
		"type":     func(p *models.Post) { p.PlatformPostType = "image-post" },
	} {
		built := *orig
		change(&built)
		err := f.db.RunInTx(f.ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			_, err := pieces.JoinForClone(ctx, tx, &built, "user-1", piece.JoinOptions{})
			return err
		})
		if !errors.Is(err, piece.ErrSourceChanged) {
			t.Errorf("%s: err = %v, want ErrSourceChanged", name, err)
		}
	}
	if p := f.get(t, orig.ID); p.PieceID != nil {
		t.Errorf("a refused copy left the source in set %s", *p.PieceID)
	}
}

// Deleting an original while a copy of its adaptation joins the set takes the
// set's lock first, as the copy does, so neither deadlocks.
func TestDeletingAnOriginalWhileItsSetGrows(t *testing.T) {
	f := newLinkFixture(t)
	for round := range 8 {
		orig := f.post(t, "T", "Body")
		adaptation := f.clone(t, orig.ID, true)
		var wg sync.WaitGroup
		var cloneErr, deleteErr error
		wg.Go(func() {
			opts := clone.DefaultOptions("user-1", clone.TriggerAPI)
			opts.Link = true
			_, cloneErr = f.svc.Clone(f.ctx, adaptation.ID, opts)
		})
		wg.Go(func() { _, deleteErr = f.posts.Delete(f.ctx, orig.ID) })
		wg.Wait()
		if cloneErr != nil || deleteErr != nil {
			t.Fatalf("round %d: clone err = %v, delete err = %v", round, cloneErr, deleteErr)
		}
	}
}
