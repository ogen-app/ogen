package post_assistant

import (
	"context"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
)

// The assistant's copy is an adaptation, kept with the post in its set.
func TestToolClonePost_KeepsTheCopyInTheSet(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	// One connection with FKs off, so the post can be seeded without a campaign.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("SET session_replication_role = replica"); err != nil {
		t.Fatalf("disable fks: %v", err)
	}
	ctx := tenantctx.With(context.Background(), models.DefaultTenantID)
	posts := repository.NewPostRepository(db)
	now := time.Now().UTC()
	src := &models.Post{
		ID: "src", CampaignID: "camp-1", Title: "Launch", Content: "Body",
		MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
		Status: models.PostStatusDraft, CTAType: models.CTATypeNone, CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := posts.Create(ctx, src); err != nil {
		t.Fatal(err)
	}
	svc := clone.New(db, posts, repository.NewPostVersionRepository(db), repository.NewPostAttachmentRepository(db),
		repository.NewPlatformRepository(db), repository.NewPostLogRepository(db), nil, nil).
		WithPieces(piece.New(db, posts, repository.NewPieceRepository(db)))

	st := &requestState{postID: "src", actor: "user-1", cloneSvc: svc}
	out, err := toolClonePost(withRequestState(ctx, st), ClonePostInput{})
	if err != nil {
		t.Fatalf("clonePost: %v", err)
	}
	copied, err := posts.GetByID(ctx, out.NewPostID)
	if err != nil {
		t.Fatal(err)
	}
	if copied.Piece == nil || copied.Piece.OriginalPostID != "src" || copied.Piece.Size != 2 {
		t.Fatalf("copy piece = %+v, want a set of 2 with src as original", copied.Piece)
	}
}
