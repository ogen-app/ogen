package piece_test

import (
	"context"
	"slices"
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
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

const (
	linkedIn = "AXqWG7U2qnpt"
	threads  = "pQ4yxT3SuE57"
	// otherTenant is a second workspace, for isolation checks.
	otherTenant = "t-pieces-other"
)

// hub keeps the events published to it.
type hub struct {
	eventhub.Hub
	mu     sync.Mutex
	events []eventhub.Event
}

func (h *hub) Publish(_ context.Context, ev eventhub.Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, ev)
	return nil
}

// changes are the post.piece_changed events since the last call, as
// "<post id>:<change>", sorted.
func (h *hub) changes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, ev := range h.events {
		if ev.Type == "post.piece_changed" {
			out = append(out, ev.Topic[len("entity:post:"):]+":"+ev.Payload.(map[string]any)["change"].(string))
		}
	}
	h.events = nil
	slices.Sort(out)
	return out
}

type fixture struct {
	db    *bun.DB
	ctx   context.Context
	posts repository.PostRepository
	logs  repository.PostLogRepository
	svc   *piece.Service
	dates *update.Service
	hub   *hub
	// minute orders the posts' creation.
	minute int
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := tenantctx.With(context.Background(), models.DefaultTenantID)
	now := time.Now().UTC()
	if _, err := db.NewInsert().Model(&models.Tenant{ID: otherTenant, Name: "Other", Slug: "pieces-other", TierID: models.DefaultTierID, CreatedAt: now, UpdatedAt: now}).Exec(context.Background()); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('user-1', 'Owner', 'o@x.test', 'default', 'acc')`,
		`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`,
		`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id, timezone) VALUES
			('c1', 'One', 'launch', 'user-1', 'default', 'Europe/Kyiv'), ('c2', 'Two', 'launch', 'user-1', 'default', ''),
			('c-other', 'Theirs', 'launch', 'user-1', '` + otherTenant + `', '')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	posts := repository.NewPostRepository(db)
	logs := repository.NewPostLogRepository(db)
	h := &hub{}
	dates := &update.Service{Posts: posts, Logs: logs}
	svc := piece.New(db, posts, repository.NewPieceRepository(db)).
		WithEvents(logs, h).
		WithMoveDate(dates.MoveDate)
	return &fixture{db: db, ctx: ctx, posts: posts, logs: logs, svc: svc, dates: dates, hub: h}
}

// postOpts shape a seeded post.
type postOpts struct {
	campaign  string
	platform  string
	status    models.PostStatus
	scheduled *time.Time
	title     string
	content   string
	tenant    string
}

// post seeds a post; later posts are created later.
func (f *fixture) post(t *testing.T, o postOpts) *models.Post {
	t.Helper()
	id, err := models.NewID()
	if err != nil {
		t.Fatal(err)
	}
	f.minute++
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(f.minute) * time.Minute)
	p := &models.Post{
		ID: id, CampaignID: cmpOr(o.campaign, "c1"), PlatformID: cmpOr(o.platform, linkedIn), PlatformPostType: "text-post",
		Title: cmpOr(o.title, "Post "+id), Content: cmpOr(o.content, "Body of "+id),
		MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
		Status: models.PostStatus(cmpOr(string(o.status), string(models.PostStatusDraft))), ScheduledAt: o.scheduled,
		CTAType: models.CTATypeNone, CreatedBy: "user-1", CreatedAt: at, UpdatedAt: at,
	}
	ctx := f.ctx
	if o.tenant != "" {
		ctx = tenantctx.With(context.Background(), o.tenant)
	}
	if err := f.posts.Create(ctx, p); err != nil {
		t.Fatalf("create post: %v", err)
	}
	return p
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// get reads a post with its set.
func (f *fixture) get(t *testing.T, id string) *models.Post {
	t.Helper()
	p, err := f.posts.GetByID(f.ctx, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return p
}

// link links ids into id's set and fails the test on error.
func (f *fixture) link(t *testing.T, id string, ids ...string) {
	t.Helper()
	if err := f.svc.Link(f.ctx, id, ids, "user-1"); err != nil {
		t.Fatalf("link %v into %s: %v", ids, id, err)
	}
}

// members is post id's set as its read shows it: the original, then the
// member ids in member order.
func (f *fixture) members(t *testing.T, id string) (string, []string) {
	t.Helper()
	p := f.get(t, id)
	if p.Piece == nil {
		return "", nil
	}
	ids := make([]string, len(p.Piece.Members))
	for i, m := range p.Piece.Members {
		ids[i] = m.PostID
	}
	return p.Piece.OriginalPostID, ids
}

// version is the post's adapted_from_version_id, "" when unset.
func (f *fixture) version(t *testing.T, id string) string {
	t.Helper()
	if v := f.get(t, id).AdaptedFromVersionID; v != nil {
		return *v
	}
	return ""
}

// latestVersion is the id and content of the post's newest version.
func (f *fixture) latestVersion(t *testing.T, id string) (string, string) {
	t.Helper()
	v, err := repository.NewPostVersionRepository(f.db).GetLatestByPostID(f.ctx, id)
	if err != nil || v == nil {
		t.Fatalf("latest version of %s: %v, %v", id, v, err)
	}
	return v.ID, v.Content
}

// pieceCount is how many sets the workspace has.
func (f *fixture) pieceCount(t *testing.T) int {
	t.Helper()
	var ids []string
	if err := f.db.NewSelect().Model((*models.ContentPiece)(nil)).Column("pc.id").Scan(f.ctx, &ids); err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

// logged reports the post's log events of type event.
func (f *fixture) logged(t *testing.T, id string, event models.PostLogEventType) []models.PostLog {
	t.Helper()
	entries, err := f.logs.ListByPostID(f.ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(entries, func(e models.PostLog) bool { return e.EventType != event })
}

func at(day, hour int) *time.Time {
	return new(time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC))
}
