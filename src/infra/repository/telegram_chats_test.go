package repository_test

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestTelegramPendingChat(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantCtx()
	chats := repository.NewTelegramChatRepository(db)

	// The connect answers before the sync has mirrored the account.
	if err := chats.RememberChat(ctx, "tg-acc-1", models.ChatTypeSupergroup, "-100777"); err != nil {
		t.Fatalf("remember: %v", err)
	}
	now := time.Now().UTC()
	acct := &models.SocialAccount{
		ID: "tg-acc-1", Platform: "telegram", ProfileID: "p1", Username: "beta", DisplayName: "Beta",
		IsActive: true, RawJSON: "{}", ConnectedAt: now, LastSyncedAt: now,
	}
	if _, err := db.NewInsert().Model(acct).Exec(ctx); err != nil {
		t.Fatalf("mirror account: %v", err)
	}
	if err := chats.ApplyPendingChats(ctx); err != nil {
		t.Fatalf("apply: %v", err)
	}
	var got models.SocialAccount
	if err := db.NewSelect().Model(&got).Where("sa.id = ?", "tg-acc-1").Scan(ctx); err != nil {
		t.Fatalf("read account: %v", err)
	}
	if got.ChatType != models.ChatTypeSupergroup || got.ChatID != "-100777" {
		t.Fatalf("chat = %q/%q, want the remembered chat", got.ChatType, got.ChatID)
	}
	left, err := repository.CountRows(ctx, db.NewSelect().Model((*models.TelegramPendingChat)(nil)))
	if err != nil || left != 0 {
		t.Fatalf("pending left = %d, %v; want none", left, err)
	}

	// A re-connect of a mirrored account stores the chat at once and clears
	// the publish issue.
	if _, err := chats.SetPublishIssue(ctx, "tg-acc-1", models.PublishIssueBotNotAdmin, now); err != nil {
		t.Fatal(err)
	}
	if err := chats.RememberChat(ctx, "tg-acc-1", models.ChatTypeSupergroup, "-100777"); err != nil {
		t.Fatal(err)
	}
	if err := db.NewSelect().Model(&got).Where("sa.id = ?", "tg-acc-1").Scan(ctx); err != nil {
		t.Fatal(err)
	}
	if got.PublishIssue != "" {
		t.Fatalf("publish issue = %q, want cleared by the re-connect", got.PublishIssue)
	}
}
