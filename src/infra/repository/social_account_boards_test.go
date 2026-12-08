package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

func TestSocialAccountBoards(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	repo := repository.NewSocialAccountBoardRepository(db)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	board := func(id, name string) models.SocialAccountBoard {
		return models.SocialAccountBoard{BoardID: id, Name: name, Privacy: "public"}
	}

	// Recorded at connect, before the first refresh.
	if err := repo.Upsert(ctx, models.SocialAccountBoard{SocialAccountID: "acc", BoardID: "b2", Name: "Baking", RefreshedAt: now}); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.SetDefault(ctx, "acc", "b2"); err != nil || !ok {
		t.Fatalf("SetDefault = %v, %v", ok, err)
	}

	// A refresh keeps the default and drops boards gone from Pinterest.
	if err := repo.Replace(ctx, "acc", []models.SocialAccountBoard{board("b1", "Recipes"), board("b2", "Baking basics"), board("b3", "Kitchen")}, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.TouchUsed(ctx, "acc", "b3", now); err != nil {
		t.Fatal(err)
	}
	if err := repo.Replace(ctx, "acc", []models.SocialAccountBoard{board("b2", "Baking basics"), board("b3", "Kitchen")}, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err := repo.List(ctx, "acc")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].BoardID != "b3" || got[0].LastUsedAt == nil {
		t.Fatalf("list (recent first) = %+v", got)
	}
	if !got[1].IsDefault || got[1].Name != "Baking basics" || !got[1].RefreshedAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("default board after refresh = %+v", got[1])
	}
	if _, err := repo.Get(ctx, "acc", "b1"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("deleted board: %v", err)
	}

	// Moving the default leaves exactly one.
	if ok, err := repo.SetDefault(ctx, "acc", "b3"); err != nil || !ok {
		t.Fatalf("SetDefault b3 = %v, %v", ok, err)
	}
	if b, _ := repo.Get(ctx, "acc", "b2"); b.IsDefault {
		t.Fatal("b2 still default")
	}
	if ok, _ := repo.SetDefault(ctx, "acc", "missing"); ok {
		t.Fatal("SetDefault on an unknown board reported found")
	}

	// Another tenant sees nothing.
	if other, err := repo.List(tenantctx.With(context.Background(), "tenant-other"), "acc"); err != nil || len(other) != 0 {
		t.Fatalf("other tenant = %v, %v", other, err)
	}
}
