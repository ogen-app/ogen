package repository_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// ListByPostIDs reads the rows of the given posts, the tenant's only, and
// leaves the per-platform payload out.
func TestPostAnalyticsListByPostIDs(t *testing.T) {
	db := openMigratedDB(t)
	repo := repository.NewPostAnalyticsRepository(db)
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	ctxA := tenantCtx()
	ctxB := tenantctx.With(context.Background(), "tenant-b")
	for ctx, id := range map[context.Context]string{ctxA: "mine", ctxB: "theirs"} {
		if err := repo.Upsert(ctx, &models.PostAnalytics{
			PostID: id, PublisherPostID: "z-" + id, Publisher: models.PublisherZernio, Platform: "LinkedIn", Likes: 4,
			PublishedAt: &at, PlatformAnalytics: models.PlatformAnalyticsList{{Platform: "linkedin"}},
			FirstSeenAt: at, LastChangedAt: at, LastCheckedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := repo.ListByPostIDs(ctxA, []string{"mine", "theirs", "gone"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].PostID != "mine" || rows[0].Likes != 4 || len(rows[0].PlatformAnalytics) != 0 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows, err := repo.ListByPostIDs(ctxA, nil); err != nil || rows != nil {
		t.Errorf("no ids = %v, %v", rows, err)
	}
}

// PublishedPieceMembers and PublishedInCampaign read published posts with
// their set's original; ScopeKeysByID names a post's set.
func TestPostRepositoryPieceAnalyticsReads(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	posts := repository.NewPostRepository(db)
	day := func(d int) *time.Time { return new(time.Date(2026, 12, d, 9, 0, 0, 0, time.UTC)) }
	seed := func(id, piece string, status models.PostStatus, published, scheduled *time.Time) {
		t.Helper()
		p := &models.Post{ID: id, CampaignID: "c1", PlatformID: "plat-" + id, Title: "T " + id, Content: "x",
			MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{}, Status: status, PublishedAt: published,
			ScheduledAt: scheduled, CTAType: models.CTATypeNone, CreatedBy: "user-1", CreatedAt: *day(1), UpdatedAt: *day(1)}
		if piece != "" {
			p.PieceID = &piece
		}
		if _, err := db.NewInsert().Model(p).Exec(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.NewInsert().Model(&models.ContentPiece{ID: "s1", CampaignID: "c1", OriginalPostID: "o"}).Exec(ctx); err != nil {
		t.Fatal(err)
	}
	seed("o", "s1", models.PostStatusDraft, nil, day(9))
	seed("late", "s1", models.PostStatusPublished, day(8), day(8))
	seed("early", "s1", models.PostStatusPublished, day(3), day(3))
	seed("solo", "", models.PostStatusPublished, day(4), nil)
	seed("old", "", models.PostStatusPublished, day(1), nil)

	members, err := posts.PublishedPieceMembers(ctx, []string{"s1"})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, len(members))
	for i, m := range members {
		ids[i] = m.ID
	}
	if !slices.Equal(ids, []string{"early", "late"}) {
		t.Fatalf("members = %v, want the published in member order", ids)
	}
	if m := members[0]; m.PieceID != "s1" || m.OriginalPostID != "o" || m.OriginalTitle != "T o" || m.OriginalPublishedAt != nil || m.PlatformID != "plat-early" {
		t.Errorf("member = %+v", m)
	}

	inWindow, err := posts.PublishedInCampaign(ctx, "c1", *day(2), *day(5))
	if err != nil {
		t.Fatal(err)
	}
	if len(inWindow) != 2 || inWindow[0].ID != "early" || inWindow[0].PieceID != "s1" || inWindow[1].ID != "solo" || inWindow[1].PieceID != "" {
		t.Fatalf("in window = %+v", inWindow)
	}

	keys, err := posts.ScopeKeysByID(ctx, []string{"late", "solo"})
	if err != nil || keys["late"].PieceID != "s1" || keys["solo"].PieceID != "" {
		t.Errorf("scope keys = %+v, %v", keys, err)
	}
}
