package repository_test

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

var pieceT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// seedPiecePost inserts a post into campaign, in set piece ("" for none),
// created minute minutes after pieceT0.
func seedPiecePost(ctx context.Context, t *testing.T, db *bun.DB, id, campaign, piece string, status models.PostStatus, scheduled *time.Time, minute int) {
	t.Helper()
	post := &models.Post{
		ID: id, CampaignID: campaign, PlatformID: "plat-" + id, PlatformPostType: "text-post", SocialAccountID: "acct-" + id,
		Title: id, Content: "Body " + id, MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
		Status: status, ScheduledAt: scheduled, CTAType: models.CTATypeNone, CreatedBy: "user-1",
		CreatedAt: pieceT0.Add(time.Duration(minute) * time.Minute), UpdatedAt: pieceT0,
	}
	if piece != "" {
		post.PieceID = &piece
	}
	if _, err := db.NewInsert().Model(post).Exec(ctx); err != nil {
		t.Fatalf("seed post %s: %v", id, err)
	}
}

func seedPiece(ctx context.Context, t *testing.T, db *bun.DB, id, campaign, original string) {
	t.Helper()
	piece := &models.ContentPiece{ID: id, CampaignID: campaign, OriginalPostID: original}
	if _, err := db.NewInsert().Model(piece).Exec(ctx); err != nil {
		t.Fatalf("seed piece %s: %v", id, err)
	}
}

// pieceQueryCounter counts the statements that read sets.
type pieceQueryCounter struct{ n atomic.Int32 }

func (h *pieceQueryCounter) BeforeQuery(ctx context.Context, e *bun.QueryEvent) context.Context {
	if strings.Contains(e.Query, "content_pieces") {
		h.n.Add(1)
	}
	return ctx
}

func (h *pieceQueryCounter) AfterQuery(context.Context, *bun.QueryEvent) {}

func memberIDs(s *models.PieceSummary) []string {
	ids := make([]string, len(s.Members))
	for i, m := range s.Members {
		ids[i] = m.PostID
	}
	return ids
}

// Every post read carries its whole set, whatever the read's filter, in
// member order, and costs one query only when a post is in a set.
func TestPostRepository_PieceSummaries(t *testing.T) {
	db := openMigratedDB(t)
	counter := &pieceQueryCounter{}
	db.AddQueryHook(counter)
	ctx := tenantCtx()
	repo := repository.NewPostRepository(db)

	day := func(n int) *time.Time { return new(pieceT0.Add(time.Duration(n) * 24 * time.Hour)) }

	// pc1: scheduled members by date, then the unscheduled by creation.
	seedPiece(ctx, t, db, "pc1", "c1", "orig")
	seedPiecePost(ctx, t, db, "orig", "c1", "pc1", models.PostStatusScheduled, day(2), 0)
	seedPiecePost(ctx, t, db, "early", "c1", "pc1", models.PostStatusDraft, day(1), 1)
	seedPiecePost(ctx, t, db, "ready", "c1", "pc1", models.PostStatusReadyForPublish, nil, 2)
	seedPiecePost(ctx, t, db, "failed", "c1", "pc1", models.PostStatusFailed, nil, 3)
	seedPiecePost(ctx, t, db, "manual", "c1", "pc1", models.PostStatusScheduledForManualPublish, nil, 4)
	// Moved to another campaign: no longer a member of pc1.
	seedPiecePost(ctx, t, db, "moved", "c2", "pc1", models.PostStatusDraft, nil, 5)
	// pc2: its other member was deleted, leaving a set of one.
	seedPiece(ctx, t, db, "pc2", "c1", "lonely")
	seedPiecePost(ctx, t, db, "lonely", "c1", "pc2", models.PostStatusDraft, nil, 6)
	// pc3: its original moved to another campaign.
	seedPiece(ctx, t, db, "pc3", "c1", "gone-orig")
	seedPiecePost(ctx, t, db, "gone-orig", "c2", "pc3", models.PostStatusDraft, nil, 7)
	seedPiecePost(ctx, t, db, "left-1", "c1", "pc3", models.PostStatusDraft, nil, 8)
	seedPiecePost(ctx, t, db, "left-2", "c1", "pc3", models.PostStatusDraft, nil, 9)
	// pc4 and pc5: two more sets of two.
	seedPiece(ctx, t, db, "pc4", "c3", "p4a")
	seedPiecePost(ctx, t, db, "p4a", "c3", "pc4", models.PostStatusPublished, nil, 10)
	seedPiecePost(ctx, t, db, "p4b", "c3", "pc4", models.PostStatusDraft, nil, 11)
	seedPiece(ctx, t, db, "pc5", "c3", "p5a")
	seedPiecePost(ctx, t, db, "p5a", "c3", "pc5", models.PostStatusDraft, nil, 12)
	seedPiecePost(ctx, t, db, "p5b", "c3", "pc5", models.PostStatusDraft, nil, 13)
	// Alone.
	seedPiecePost(ctx, t, db, "solo", "c4", "", models.PostStatusDraft, nil, 14)

	wantMembers := []string{"early", "orig", "ready", "failed", "manual"}

	t.Run("summary", func(t *testing.T) {
		posts, err := repo.Query(ctx, models.PostQuery{ScopeCampaign: "c1"})
		if err != nil {
			t.Fatal(err)
		}
		byID := map[string]models.Post{}
		for _, p := range posts {
			byID[p.ID] = p
		}
		for _, id := range wantMembers {
			s := byID[id].Piece
			if s == nil {
				t.Fatalf("%s has no piece", id)
			}
			if s.ID != "pc1" || s.OriginalPostID != "orig" || s.Size != 5 || s.Ready != 2 || s.IsOriginal != (id == "orig") {
				t.Errorf("%s piece = %+v", id, *s)
			}
			if got := memberIDs(s); !slices.Equal(got, wantMembers) {
				t.Errorf("%s members = %v, want %v", id, got, wantMembers)
			}
		}
		m := byID["orig"].Piece.Members[1]
		if m.PlatformID != "plat-orig" || m.SocialAccountID != "acct-orig" || m.PostType != "text-post" ||
			m.Status != models.PostStatusScheduled || m.ScheduledAt == nil || !m.ScheduledAt.Equal(*day(2)) {
			t.Errorf("member = %+v", m)
		}
		for _, id := range []string{"lonely", "left-1", "left-2"} {
			if s := byID[id].Piece; s != nil {
				t.Errorf("%s piece = %+v, want none", id, *s)
			}
		}
	})

	t.Run("filtered read lists the whole set", func(t *testing.T) {
		posts, err := repo.Query(ctx, models.PostQuery{
			Status:         models.AssetValueFilter{Any: []string{"draft"}},
			ScheduledAfter: day(1), ScheduledBefore: new(day(1).Add(time.Hour)),
		})
		if err != nil || len(posts) != 1 || posts[0].ID != "early" {
			t.Fatalf("posts = %v, %v; want early", posts, err)
		}
		if got := memberIDs(posts[0].Piece); !slices.Equal(got, wantMembers) {
			t.Errorf("members = %v, want %v", got, wantMembers)
		}
	})

	t.Run("moved post", func(t *testing.T) {
		p, err := repo.GetByID(ctx, "moved")
		if err != nil {
			t.Fatal(err)
		}
		if p.Piece != nil {
			t.Errorf("moved post piece = %+v, want none", *p.Piece)
		}
		p, err = repo.GetByID(ctx, "gone-orig")
		if err != nil || p.Piece != nil {
			t.Errorf("moved original piece = %+v, %v; want none", p.Piece, err)
		}
	})

	t.Run("one query", func(t *testing.T) {
		counter.n.Store(0)
		posts, err := repo.Query(ctx, models.PostQuery{IDs: []string{"orig", "p4a", "p5b", "solo"}})
		if err != nil || len(posts) != 4 {
			t.Fatalf("posts = %d, %v", len(posts), err)
		}
		if n := counter.n.Load(); n != 1 {
			t.Errorf("%d set queries for posts in 3 sets, want 1", n)
		}
		counter.n.Store(0)
		if _, err := repo.Query(ctx, models.PostQuery{ScopeCampaign: "c4"}); err != nil {
			t.Fatal(err)
		}
		if n := counter.n.Load(); n != 0 {
			t.Errorf("%d set queries for posts in no set, want 0", n)
		}
	})

	t.Run("member ids", func(t *testing.T) {
		pieces := repository.NewPieceRepository(db)
		ids, err := pieces.MemberIDs(ctx, "pc1")
		if err != nil || !slices.Equal(ids, wantMembers) {
			t.Errorf("MemberIDs(pc1) = %v, %v; want %v", ids, err, wantMembers)
		}
		for _, hidden := range []string{"pc2", "pc3", "none"} {
			if ids, err := pieces.MemberIDs(ctx, hidden); err != nil || len(ids) != 0 {
				t.Errorf("MemberIDs(%s) = %v, %v; want none", hidden, ids, err)
			}
		}
		piece, err := pieces.GetByID(ctx, "pc1")
		if err != nil || piece.OriginalPostID != "orig" || piece.CampaignID != "c1" {
			t.Errorf("GetByID(pc1) = %+v, %v", piece, err)
		}
	})
}

// Another workspace's set never shows, even to a post that names it.
func TestPostRepository_PieceSummariesTenantIsolation(t *testing.T) {
	db := openMigratedDB(t)
	repo := repository.NewPostRepository(db)
	ctxA := tenantCtx()
	ctxB := tenantctx.With(context.Background(), "tenant-b")

	seedPiece(ctxB, t, db, "pcb", "cb", "b1")
	seedPiecePost(ctxB, t, db, "b1", "cb", "pcb", models.PostStatusDraft, nil, 0)
	seedPiecePost(ctxB, t, db, "b2", "cb", "pcb", models.PostStatusDraft, nil, 1)
	// Tenant A's post claims B's set, in B's campaign id.
	seedPiecePost(ctxA, t, db, "a1", "cb", "pcb", models.PostStatusDraft, nil, 2)

	p, err := repo.GetByID(ctxA, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if p.Piece != nil {
		t.Errorf("a1 piece = %+v, want none", *p.Piece)
	}
	if ids, err := repository.NewPieceRepository(db).MemberIDs(ctxA, "pcb"); err != nil || len(ids) != 0 {
		t.Errorf("tenant A MemberIDs(pcb) = %v, %v; want none", ids, err)
	}
	if p, err := repo.GetByID(ctxB, "b2"); err != nil || p.Piece == nil || p.Piece.Size != 2 {
		t.Errorf("tenant B b2 piece = %+v, %v; want a set of 2", p, err)
	}
}

// A whole-row write of a post loaded before it joined a set keeps the set.
func TestPostRepository_UpdateKeepsMembership(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	repo := repository.NewPostRepository(db)

	seedPiecePost(ctx, t, db, "orig", "c1", "", models.PostStatusDraft, nil, 0)
	seedPiecePost(ctx, t, db, "sched", "c1", "", models.PostStatusScheduled, nil, 1)
	stale, err := repo.GetRowByID(ctx, "orig")
	if err != nil {
		t.Fatal(err)
	}
	staleScheduled, err := repo.GetRowByID(ctx, "sched")
	if err != nil {
		t.Fatal(err)
	}

	seedPiece(ctx, t, db, "pc1", "c1", "orig")
	if _, err := db.NewUpdate().Model((*models.Post)(nil)).
		Set("piece_id = ?", "pc1").Set("adapted_from_version_id = ?", "v1").
		Where("id IN (?)", bun.List([]string{"orig", "sched"})).Exec(ctx); err != nil {
		t.Fatal(err)
	}

	stale.Title = "Edited"
	if err := repo.Update(ctx, stale, "used_asset_ids"); err != nil {
		t.Fatal(err)
	}
	staleScheduled.Title = "Edited"
	if ok, err := repo.UpdateWhileScheduled(ctx, staleScheduled, ""); err != nil || !ok {
		t.Fatalf("UpdateWhileScheduled = %v, %v", ok, err)
	}

	for _, id := range []string{"orig", "sched"} {
		got, err := repo.GetRowByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Title != "Edited" {
			t.Errorf("%s title = %q, want the edit written", id, got.Title)
		}
		if got.PieceID == nil || *got.PieceID != "pc1" || got.AdaptedFromVersionID == nil || *got.AdaptedFromVersionID != "v1" {
			t.Errorf("%s piece_id = %v, adapted_from_version_id = %v; want pc1, v1", id, got.PieceID, got.AdaptedFromVersionID)
		}
	}
}
