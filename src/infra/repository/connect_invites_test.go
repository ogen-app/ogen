package repository_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

func seedConnectInvite(t *testing.T, db *bun.DB, id, status string, expiresAt time.Time, accountID string, usedAt *time.Time) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := db.NewInsert().Model(&models.ConnectInvite{
		ID: id, TenantID: models.DefaultTenantID, Platform: "linkedin", TokenHash: "h-" + id, TokenSealed: []byte("s"),
		CreatedBy: "user-1", Status: status, ExpiresAt: expiresAt, SocialAccountID: accountID, UsedAt: usedAt,
		CreatedAt: now, UpdatedAt: now,
	}).Exec(t.Context()); err != nil {
		t.Fatalf("seed invite %s: %v", id, err)
	}
}

func TestConnectInviteLinkAccounts(t *testing.T) {
	db := openMigratedDB(t)
	ctx := tenantctx.With(t.Context(), models.DefaultTenantID)
	now := time.Now().UTC()
	if _, err := db.NewInsert().Model(&models.SocialAccount{
		TenantScoped: models.TenantScoped{TenantID: models.DefaultTenantID},
		ID:           "acc1", Platform: "linkedin", ProfileID: "p1", RawJSON: "{}", ConnectedAt: now, LastSyncedAt: now,
	}).Exec(ctx); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	earlier, later := now.Add(-time.Hour), now
	seedConnectInvite(t, db, "ci-old", models.ConnectInviteConnected, now.Add(time.Hour), "acc1", &earlier)
	seedConnectInvite(t, db, "ci-new", models.ConnectInviteConnected, now.Add(time.Hour), "acc1", &later)
	seedConnectInvite(t, db, "ci-other", models.ConnectInviteConnected, now.Add(time.Hour), "acc-not-mirrored", &later)

	repo := repository.NewConnectInviteRepository(db)
	n, err := repo.LinkAccounts(ctx, models.DefaultTenantID)
	if err != nil || n != 1 {
		t.Fatalf("link: n=%d err=%v, want 1", n, err)
	}
	var got models.SocialAccount
	if err := db.NewSelect().Model(&got).Where("sa.id = ?", "acc1").Scan(ctx); err != nil {
		t.Fatalf("read account: %v", err)
	}
	if got.ConnectedViaInviteID != "ci-new" {
		t.Fatalf("connected_via_invite_id = %q, want the latest link ci-new", got.ConnectedViaInviteID)
	}
	if n, err := repo.LinkAccounts(ctx, models.DefaultTenantID); err != nil || n != 0 {
		t.Fatalf("second link: n=%d err=%v, want 0", n, err)
	}
}

func TestConnectInviteExpiredToNotify(t *testing.T) {
	db := openMigratedDB(t)
	now := time.Now().UTC()
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	seedConnectInvite(t, db, "ci-pending", models.ConnectInvitePending, past, "", nil)
	seedConnectInvite(t, db, "ci-failed", models.ConnectInviteFailed, past, "", nil)
	seedConnectInvite(t, db, "ci-revoked", models.ConnectInviteRevoked, past, "", nil)
	seedConnectInvite(t, db, "ci-connected", models.ConnectInviteConnected, past, "acc1", &past)
	seedConnectInvite(t, db, "ci-live", models.ConnectInvitePending, future, "", nil)

	repo := repository.NewConnectInviteRepository(db)
	invs, err := repo.ListExpiredToNotify(t.Context(), now, 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var ids []string
	for _, inv := range invs {
		ids = append(ids, inv.ID)
	}
	if strings.Join(ids, ",") != "ci-pending,ci-failed" && strings.Join(ids, ",") != "ci-failed,ci-pending" {
		t.Fatalf("expired to notify = %v, want ci-pending and ci-failed", ids)
	}
	if ok, err := repo.MarkExpiredNotifiedTx(t.Context(), db, "ci-pending", now); err != nil || !ok {
		t.Fatalf("mark: ok=%v err=%v", ok, err)
	}
	if ok, _ := repo.MarkExpiredNotifiedTx(t.Context(), db, "ci-pending", now); ok {
		t.Fatalf("marked twice")
	}
	// A link extended after it was listed, or revoked, isn't marked.
	for _, id := range []string{"ci-live", "ci-revoked"} {
		if ok, err := repo.MarkExpiredNotifiedTx(t.Context(), db, id, now); err != nil || ok {
			t.Fatalf("mark %s: ok=%v err=%v, want not marked", id, ok, err)
		}
	}
	invs, _ = repo.ListExpiredToNotify(t.Context(), now, 10)
	if len(invs) != 1 || invs[0].ID != "ci-failed" {
		t.Fatalf("after mark: %v", invs)
	}
}

// TestConnectionExpiringAskOwnerMigration checks the migration gives the
// stored connection_expiring template its new body only while the row still
// holds the previous default.
func TestConnectionExpiringAskOwnerMigration(t *testing.T) {
	db := openMigratedDB(t)
	ctx := t.Context()
	up, err := os.ReadFile("../database/migrations/20261225100622_connection_expiring_ask_owner.up.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	// The statement quotes, in order: the new html and text, then the
	// previous html and text it replaces.
	parts := strings.Split(string(up), "$tmpl$")
	if len(parts) != 9 {
		t.Fatalf("migration has %d quoted parts, want 8", len(parts)-1)
	}
	newHTML, newText, oldHTML, oldText := parts[1], parts[3], parts[5], parts[7]
	current, err := os.ReadFile("../email/templates/defaults/connection_expiring.html.tmpl")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	if newHTML != string(current) {
		t.Fatalf("the migration's new html is not the embedded default")
	}

	put := func(html, text string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "DELETE FROM email_templates WHERE key = 'connection_expiring'"); err != nil {
			t.Fatalf("clear: %v", err)
		}
		if _, err := db.NewInsert().Model(&models.EmailTemplate{
			Key: "connection_expiring", Subject: "s", HTML: html, Text: text, Kind: models.EmailKindTransactional, Version: 1,
		}).Exec(ctx); err != nil {
			t.Fatalf("seed template: %v", err)
		}
	}
	stored := func() models.EmailTemplate {
		t.Helper()
		var got models.EmailTemplate
		if err := db.NewSelect().Model(&got).Where("key = ?", "connection_expiring").Scan(ctx); err != nil {
			t.Fatalf("read template: %v", err)
		}
		return got
	}

	put(oldHTML, oldText)
	if _, err := db.ExecContext(ctx, string(up)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if got := stored(); got.HTML != newHTML || got.Text != newText || got.Version != 2 {
		t.Fatalf("previous default not replaced: version %d", got.Version)
	}

	put("<p>edited</p>", oldText)
	if _, err := db.ExecContext(ctx, string(up)); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if got := stored(); got.HTML != "<p>edited</p>" || got.Version != 1 {
		t.Fatalf("edited template overwritten")
	}
}
