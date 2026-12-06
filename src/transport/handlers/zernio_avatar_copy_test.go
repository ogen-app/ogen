package handlers_test

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// recordingCopier records the tenant and backlog of each CopyPending call.
type recordingCopier struct {
	repo repository.AvatarCopyRepository

	mu      sync.Mutex
	backlog map[string][]string // tenant → account ids
}

func (c *recordingCopier) CopyPending(ctx context.Context) error {
	tid, _ := tenantctx.From(ctx)
	rows, err := c.repo.ListAvatarBacklog(ctx, 3, 10)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range rows {
		c.backlog[tid] = append(c.backlog[tid], r.ID)
	}
	return nil
}

// A sync saves Zernio's picture link and then copies it under the account's
// tenant; once a copy is recorded the sync keeps it, and a new link from
// Zernio puts the account back in the backlog with fresh attempts.
func TestZernioSyncCopiesNewAccountPictures(t *testing.T) {
	db := mustOpenTestDBWithMigrations()

	link := "https://media.licdn.com/logo-1.jpg"
	stub := newZernioStub()
	defer stub.Close()
	stub.handle("GET", "/accounts", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC().Format(time.RFC3339)
		writeJSON(w, http.StatusOK, map[string]any{"accounts": []any{map[string]any{
			"_id": "acc-pic", "profileId": "p-a", "platform": "linkedin", "username": "acme",
			"profilePicture": link, "isActive": true, "createdAt": now, "updatedAt": now,
		}}})
	})
	stub.handle("GET", "/profiles/p-a", func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC().Format(time.RFC3339)
		writeJSON(w, http.StatusOK, map[string]any{
			"profile": map[string]any{"_id": "p-a", "name": "Ogen", "createdAt": now, "updatedAt": now},
		})
	})

	settingRepo := repository.NewSettingRepository(db)
	accountRepo := repository.NewSocialAccountRepository(db)
	copies := repository.NewAvatarCopyRepository(db)
	client := zernio.NewClient(zernio.StaticKey("k"), stub.URL, zernio.ClientOpts{Timeout: time.Second})
	integ := zernio.NewIntegration(client)
	store := &settingStoreFromRepo{repo: settingRepo}
	worker := zernio.NewWorker(integ, accountRepo, store, &quietHub{}, zernio.NewBootstrapper(integ, store, "dev"), nil,
		time.Hour, time.Minute,
		func(ctx context.Context) ([]string, error) {
			return settingRepo.ListTenantIDsByKey(ctx, zernio.SettingProfileID)
		})
	copier := &recordingCopier{repo: copies, backlog: map[string][]string{}}
	worker.SetAvatarCopier(copier)

	ctx := tenantctx.With(t.Context(), models.DefaultTenantID)
	mustUpsertSetting(t, settingRepo, ctx, zernio.SettingProfileID, "p-a")
	sync := func() {
		t.Helper()
		if err := worker.SyncOnce(tenantctx.WithSystem(t.Context())); err != nil {
			t.Fatalf("sync: %v", err)
		}
	}
	account := func() models.SocialAccount {
		t.Helper()
		rows, err := accountRepo.ListByIDs(ctx, []string{"acc-pic"})
		if err != nil || len(rows) != 1 {
			t.Fatalf("account: %v %+v", err, rows)
		}
		return rows[0]
	}

	sync()
	if got := copier.backlog[models.DefaultTenantID]; len(got) != 1 || got[0] != "acc-pic" {
		t.Fatalf("first sync copied %v, want [acc-pic] under the default tenant", copier.backlog)
	}
	if a := account(); a.SourceAvatarURL != link || a.AvatarKey != "" {
		t.Fatalf("after sync: %+v", a)
	}

	// Two failed attempts, then a copy of the current link.
	for range 2 {
		if err := copies.RecordAvatarCopyFailure(ctx, "acc-pic", link); err != nil {
			t.Fatal(err)
		}
	}
	if set, err := copies.SetAvatarCopy(ctx, "acc-pic", "https://media.licdn.com/stale.jpg", "t/x/stale"); err != nil || set {
		t.Fatalf("copy of a link the account no longer has: set=%v err=%v, want not recorded", set, err)
	}
	if set, err := copies.SetAvatarCopy(ctx, "acc-pic", link, "t/x/copy-1"); err != nil || !set {
		t.Fatalf("SetAvatarCopy: set=%v err=%v", set, err)
	}

	clear(copier.backlog)
	sync()
	if len(copier.backlog) != 0 {
		t.Fatalf("a copied link is copied again: %v", copier.backlog)
	}
	if a := account(); a.AvatarKey != "t/x/copy-1" || a.AvatarCopyFailures != 2 {
		t.Fatalf("sync overwrote the copy: %+v", a)
	}

	// Zernio reports a new link: fresh attempts, the old copy is still served
	// until a copy of the new link replaces it.
	link = "https://media.licdn.com/logo-2.jpg"
	sync()
	if got := copier.backlog[models.DefaultTenantID]; len(got) != 1 {
		t.Fatalf("a new link was not copied: %v", copier.backlog)
	}
	if a := account(); a.SourceAvatarURL != link || a.AvatarKey != "t/x/copy-1" || a.AvatarCopyFailures != 0 {
		t.Fatalf("after a new link: %+v", a)
	}

	// A link that keeps failing leaves the backlog at the cap.
	for range 3 {
		if err := copies.RecordAvatarCopyFailure(ctx, "acc-pic", link); err != nil {
			t.Fatal(err)
		}
	}
	if rows, err := copies.ListAvatarBacklog(ctx, 3, 10); err != nil || len(rows) != 0 {
		t.Fatalf("backlog after 3 failures: %v %+v, want empty", err, rows)
	}
}
