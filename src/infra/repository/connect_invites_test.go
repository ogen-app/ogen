package repository_test

import (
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

func TestConnectInviteNoticeClaim(t *testing.T) {
	db := openMigratedDB(t)
	now := time.Now().UTC()
	seedConnectInvite(t, db, "ci-1", models.ConnectInviteConnected, now.Add(time.Hour), "acc1", &now)
	repo := repository.NewConnectInviteRepository(db)
	for _, ev := range []models.ConnectInviteEvent{
		{ID: "ev-told", InviteID: "ci-1", TenantID: models.DefaultTenantID, Type: models.ConnectInviteEventCreated, CreatedAt: now.Add(-time.Minute)},
		{ID: "ev-owed", InviteID: "ci-1", TenantID: models.DefaultTenantID, Type: models.ConnectInviteEventConnected, CreatedAt: now, NoticePending: true},
	} {
		if err := repo.AddEventTx(t.Context(), db, &ev); err != nil {
			t.Fatalf("add %s: %v", ev.ID, err)
		}
	}

	owed, err := repo.ListPendingNotices(t.Context(), 10)
	if err != nil || len(owed) != 1 || owed[0].ID != "ev-owed" {
		t.Fatalf("pending = %v (err %v), want [ev-owed]", owed, err)
	}
	if ok, err := repo.ClaimNoticeTx(t.Context(), db, "ev-owed"); err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if ok, _ := repo.ClaimNoticeTx(t.Context(), db, "ev-owed"); ok {
		t.Fatalf("claimed twice")
	}
	if owed, _ := repo.ListPendingNotices(t.Context(), 10); len(owed) != 0 {
		t.Fatalf("still pending after claim: %v", owed)
	}
}
