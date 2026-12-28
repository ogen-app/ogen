// Package piecetest is a Postgres fixture for tests of sets: a workspace with
// two campaigns, a second workspace, and helpers to seed posts and read their
// sets back.
package piecetest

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
	LinkedIn = "AXqWG7U2qnpt"
	Threads  = "pQ4yxT3SuE57"
	// OtherTenant is a second workspace, for isolation checks.
	OtherTenant = "t-pieces-other"
)

// Hub keeps the events published to it.
type Hub struct {
	eventhub.Hub
	mu     sync.Mutex
	events []eventhub.Event
}

func (h *Hub) Publish(_ context.Context, ev eventhub.Event) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.events = append(h.events, ev)
	return nil
}

// Changes are the post.piece_changed events since the last call, as
// "<post id>:<change>", sorted.
func (h *Hub) Changes() []string {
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

type Fixture struct {
	DB    *bun.DB
	Ctx   context.Context
	Posts repository.PostRepository
	Logs  repository.PostLogRepository
	Svc   *piece.Service
	Dates *update.Service
	Hub   *Hub
	// minute orders the posts' creation.
	minute int
}

func New(t *testing.T) *Fixture {
	t.Helper()
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := tenantctx.With(context.Background(), models.DefaultTenantID)
	now := time.Now().UTC()
	if _, err := db.NewInsert().Model(&models.Tenant{ID: OtherTenant, Name: "Other", Slug: "pieces-other", TierID: models.DefaultTierID, CreatedAt: now, UpdatedAt: now}).Exec(context.Background()); err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('user-1', 'Owner', 'o@x.test', 'default', 'acc')`,
		`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`,
		`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id, timezone) VALUES
			('c1', 'One', 'launch', 'user-1', 'default', 'Europe/Kyiv'), ('c2', 'Two', 'launch', 'user-1', 'default', ''),
			('c-other', 'Theirs', 'launch', 'user-1', '` + OtherTenant + `', '')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	posts := repository.NewPostRepository(db)
	logs := repository.NewPostLogRepository(db)
	h := &Hub{}
	dates := &update.Service{Posts: posts, Logs: logs}
	svc := piece.New(db, posts, repository.NewPieceRepository(db)).
		WithEvents(logs, h).
		WithMoveDate(dates.MoveDate)
	return &Fixture{DB: db, Ctx: ctx, Posts: posts, Logs: logs, Svc: svc, Dates: dates, Hub: h}
}

// Opts shape a seeded post.
type Opts struct {
	Campaign  string
	Platform  string
	Status    models.PostStatus
	Scheduled *time.Time
	Title     string
	Content   string
	Tenant    string
}

// Post seeds a post; later posts are created later.
func (f *Fixture) Post(t *testing.T, o Opts) *models.Post {
	t.Helper()
	id, err := models.NewID()
	if err != nil {
		t.Fatal(err)
	}
	f.minute++
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Add(time.Duration(f.minute) * time.Minute)
	p := &models.Post{
		ID: id, CampaignID: cmpOr(o.Campaign, "c1"), PlatformID: cmpOr(o.Platform, LinkedIn), PlatformPostType: "text-post",
		Title: cmpOr(o.Title, "Post "+id), Content: cmpOr(o.Content, "Body of "+id),
		MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
		Status: models.PostStatus(cmpOr(string(o.Status), string(models.PostStatusDraft))), ScheduledAt: o.Scheduled,
		CTAType: models.CTATypeNone, CreatedBy: "user-1", CreatedAt: at, UpdatedAt: at,
	}
	ctx := f.Ctx
	if o.Tenant != "" {
		ctx = tenantctx.With(context.Background(), o.Tenant)
	}
	if err := f.Posts.Create(ctx, p); err != nil {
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

// Get reads a post with its set.
func (f *Fixture) Get(t *testing.T, id string) *models.Post {
	t.Helper()
	p, err := f.Posts.GetByID(f.Ctx, id)
	if err != nil {
		t.Fatalf("get %s: %v", id, err)
	}
	return p
}

// Link links ids into id's set and fails the test on error.
func (f *Fixture) Link(t *testing.T, id string, ids ...string) {
	t.Helper()
	if err := f.Svc.Link(f.Ctx, id, ids, "user-1"); err != nil {
		t.Fatalf("link %v into %s: %v", ids, id, err)
	}
}

// Members is post id's set as its read shows it: the original, then the
// member ids in member order.
func (f *Fixture) Members(t *testing.T, id string) (string, []string) {
	t.Helper()
	p := f.Get(t, id)
	if p.Piece == nil {
		return "", nil
	}
	ids := make([]string, len(p.Piece.Members))
	for i, m := range p.Piece.Members {
		ids[i] = m.PostID
	}
	return p.Piece.OriginalPostID, ids
}

// Version is the post's adapted_from_version_id, "" when unset.
func (f *Fixture) Version(t *testing.T, id string) string {
	t.Helper()
	if v := f.Get(t, id).AdaptedFromVersionID; v != nil {
		return *v
	}
	return ""
}

// LatestVersion is the id and content of the post's newest version.
func (f *Fixture) LatestVersion(t *testing.T, id string) (string, string) {
	t.Helper()
	v, err := repository.NewPostVersionRepository(f.DB).GetLatestByPostID(f.Ctx, id)
	if err != nil || v == nil {
		t.Fatalf("latest version of %s: %v, %v", id, v, err)
	}
	return v.ID, v.Content
}

// PieceCount is how many sets the workspace has.
func (f *Fixture) PieceCount(t *testing.T) int {
	t.Helper()
	var ids []string
	if err := f.DB.NewSelect().Model((*models.ContentPiece)(nil)).Column("pc.id").Scan(f.Ctx, &ids); err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

// Logged reports the post's log events of type event.
func (f *Fixture) Logged(t *testing.T, id string, event models.PostLogEventType) []models.PostLog {
	t.Helper()
	entries, err := f.Logs.ListByPostID(f.Ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(entries, func(e models.PostLog) bool { return e.EventType != event })
}

func At(day, hour int) *time.Time {
	return new(time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC))
}
