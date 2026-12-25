package handlers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/crypto/envelope"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/connectinvite"
)

// fakeInviteEmails records the connect-link emails queued in a transaction.
type fakeInviteEmails struct {
	mu   sync.Mutex
	sent []models.ConnectInviteEmail
}

func (f *fakeInviteEmails) EnqueueConnectInviteEmailTx(_ context.Context, _ *sql.Tx, m models.ConnectInviteEmail) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeInviteEmails) all() []models.ConnectInviteEmail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]models.ConnectInviteEmail(nil), f.sent...)
}

// connectInviteJSON is the owner view of a link, as the API returns it.
type connectInviteJSON struct {
	ID               string `json:"id"`
	Platform         string `json:"platform"`
	Kind             string `json:"kind"`
	ReconnectAccount *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"reconnectAccount"`
	RecipientName  string `json:"recipientName"`
	RecipientEmail string `json:"recipientEmail"`
	Note           string `json:"note"`
	Status         string `json:"status"`
	EmailStatus    string `json:"emailStatus"`
	CreatedBy      struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"createdBy"`
	ExpiresAt time.Time `json:"expiresAt"`
}

var _ = Describe("Connect invites (owner API)", Ordered, func() {
	const trialTenantID = "tn-connect-invites-trial"

	var (
		app          *fiber.App
		db           *bun.DB
		stub         *zernioStub
		emails       *fakeInviteEmails
		accountCount atomic.Int64
		owner        *models.User
		ownerCookie  *http.Cookie
		memberCookie *http.Cookie
		store        zernio.SettingsStore
	)
	ctx := context.Background()

	BeforeAll(func() { db = mustOpenTestDBWithMigrations() })

	BeforeEach(func() {
		stub = newZernioStub()
		emails = &fakeInviteEmails{}
		accountCount.Store(0)

		app = fiber.New(fiber.Config{
			ErrorHandler: func(c *fiber.Ctx, err error) error {
				if qe, ok := errors.AsType[*entitlements.QuotaExceededError](err); ok {
					return c.Status(fiber.StatusPaymentRequired).JSON(fiber.Map{"error": "entitlement_exceeded", "feature": qe.Key})
				}
				code := fiber.StatusInternalServerError
				if fe, ok := errors.AsType[*fiber.Error](err); ok {
					code = fe.Code
				}
				return c.Status(code).JSON(fiber.Map{"error": err.Error()})
			},
		})

		userRepo := repository.NewUserRepository(db)
		tenantRepo := repository.NewTenantRepository(db)
		sessionRepo := repository.NewSessionRepository(db)
		accountRepo := repository.NewSocialAccountRepository(db)
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)

		store = &settingStoreFromRepo{repo: repository.NewSettingRepository(db)}
		client := zernio.NewClient(zernio.StaticKey("api-key"), stub.URL, zernio.ClientOpts{Timeout: time.Second})
		integ := zernio.NewIntegration(client)
		integ.SetState(zernio.StateOK)

		kek := make([]byte, envelope.KeySize)
		_, err := rand.Read(kek)
		Expect(err).NotTo(HaveOccurred())
		cipher, err := envelope.NewCipher(kek)
		Expect(err).NotTo(HaveOccurred())

		cat, err := entitlements.LoadCatalog()
		Expect(err).NotTo(HaveOccurred())
		resolver := entitlements.NewResolver(repository.NewTenantTierVersionRepository(db), repository.NewTenantTierAssignmentRepository(db), tenantRepo, cat)
		lim := entitlements.NewLimiter(resolver, cat, entitlements.ModeEnforce).
			Register("connected_accounts", entitlements.CounterFunc(func(context.Context, string) (int64, error) { return accountCount.Load(), nil }))

		svc := &connectinvite.Service{
			DB:         db,
			Invites:    repository.NewConnectInviteRepository(db),
			Accounts:   accountRepo,
			Tenants:    tenantRepo,
			Sealer:     cipher,
			AppBaseURL: "https://app.example.com",
			Emails:     emails,
		}
		handlers.NewZernioHandler(
			integ, zernio.NewBootstrapper(integ, store, "dev"), store, repository.NewPlatformRepository(db), accountRepo,
			repository.NewPostRepository(db), nil, zernio.NewConnectLinkRateLimiter(), auth,
			repository.NewZernioConnectSessionRepository(db), cipher, "https://app.example.com",
		).WithLimiter(lim).WithConnectInvites(svc, userRepo).Register(app)

		owner = seedTenantUserWithRole(db, "Dana Reyes", "dana@example.com", "owner-password", models.RoleOwner)
		seedTenantUser(db, "Max Member", "max@example.com", "member-password")
		ownerCookie = loginCookie(app, "dana@example.com", "owner-password")
		memberCookie = loginCookie(app, "max@example.com", "member-password")
	})

	AfterEach(func() {
		stub.Close()
		for _, tbl := range []string{"connect_invite_events", "connect_invites", "social_accounts", "sessions", "users", "accounts"} {
			_, err := db.NewDelete().TableExpr(tbl).Where("1 = 1").Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := db.NewDelete().TableExpr("settings").Where("key LIKE ?", "zernio.%").Exec(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewDelete().Model((*models.Tenant)(nil)).Where("id = ?", trialTenantID).Exec(ctx)
		Expect(err).NotTo(HaveOccurred())
	})

	call := func(cookie *http.Cookie, method, path string, body any) (*http.Response, []byte) {
		GinkgoHelper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			Expect(err).NotTo(HaveOccurred())
			rd = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "/api/integrations/zernio/connect-invites"+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.AddCookie(cookie)
		resp, err := app.Test(req)
		Expect(err).NotTo(HaveOccurred())
		raw, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp, raw
	}

	create := func(cookie *http.Cookie, body fiber.Map) (connectInviteJSON, string) {
		GinkgoHelper()
		resp, raw := call(cookie, "POST", "", body)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), string(raw))
		var out struct {
			Invite connectInviteJSON `json:"invite"`
			URL    string            `json:"url"`
		}
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		return out.Invite, out.URL
	}

	errorOf := func(raw []byte) string {
		GinkgoHelper()
		var out struct {
			Error string `json:"error"`
		}
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		return out.Error
	}

	list := func(query string) []connectInviteJSON {
		GinkgoHelper()
		resp, raw := call(ownerCookie, "GET", query, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
		var out struct {
			Items []connectInviteJSON `json:"items"`
		}
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		return out.Items
	}

	It("lets only owners create and list links", func() {
		resp, raw := call(memberCookie, "POST", "", fiber.Map{"platform": "linkedin"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusForbidden), string(raw))
		resp, _ = call(memberCookie, "GET", "", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusForbidden))
	})

	It("creates a link, emails it on the owner's behalf and lists it", func() {
		inv, link := create(ownerCookie, fiber.Map{
			"platform": "linkedin", "recipientName": "Anna", "recipientEmail": "Anna@Example.com", "note": "  Please connect Bloom Coffee.  ",
		})
		Expect(link).To(HavePrefix("https://app.example.com/connect/"))
		Expect(inv.Kind).To(Equal(models.ConnectInviteKindConnect))
		Expect(inv.Status).To(Equal(models.ConnectInvitePending))
		Expect(inv.EmailStatus).To(Equal(models.ConnectInviteEmailSent))
		Expect(inv.RecipientEmail).To(Equal("anna@example.com"))
		Expect(inv.Note).To(Equal("Please connect Bloom Coffee."))
		Expect(inv.CreatedBy.ID).To(Equal(owner.ID))
		Expect(inv.CreatedBy.Name).To(Equal("Dana Reyes"))
		Expect(time.Until(inv.ExpiresAt)).To(BeNumerically("~", 7*24*time.Hour, time.Minute))

		sent := emails.all()
		Expect(sent).To(HaveLen(1))
		Expect(sent[0].ToEmail).To(Equal("anna@example.com"))
		Expect(sent[0].SenderName).To(Equal("Dana Reyes"))
		Expect(sent[0].SenderEmail).To(Equal("dana@example.com"))
		Expect(sent[0].Platform).To(Equal("LinkedIn"))
		Expect(sent[0].ConnectURL).To(Equal(link))
		Expect(sent[0].Send).To(Equal(1))

		// Only the hash is stored for lookup.
		var stored models.ConnectInvite
		Expect(db.NewSelect().Model(&stored).Where("id = ?", inv.ID).Scan(ctx)).To(Succeed())
		token := strings.TrimPrefix(link, "https://app.example.com/connect/")
		Expect(stored.TokenHash).To(Equal(models.HashInvitationToken(token)))
		Expect(string(stored.TokenSealed)).NotTo(ContainSubstring(token))

		items := list("")
		Expect(items).To(HaveLen(1))
		Expect(items[0].ID).To(Equal(inv.ID))

		resp, raw := call(ownerCookie, "GET", "/"+inv.ID, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var detail struct {
			Events []struct {
				Type string `json:"type"`
			} `json:"events"`
		}
		Expect(json.Unmarshal(raw, &detail)).To(Succeed())
		Expect(detail.Events).To(HaveLen(2))
		Expect(detail.Events[0].Type).To(Equal(models.ConnectInviteEventCreated))
		Expect(detail.Events[1].Type).To(Equal(models.ConnectInviteEventEmailed))
	})

	It("rejects a bad platform, expiry, note or reconnect account", func() {
		resp, raw := call(ownerCookie, "POST", "", fiber.Map{"platform": "tiktok"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
		Expect(errorOf(raw)).To(Equal("invalid_platform"))

		resp, raw = call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "expiresInDays": 5})
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
		Expect(errorOf(raw)).To(Equal("invalid_expiry"))

		resp, raw = call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "note": strings.Repeat("é", 501)})
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
		Expect(errorOf(raw)).To(Equal("note_too_long"))

		resp, raw = call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "reconnectAccountId": "acc_missing"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		Expect(errorOf(raw)).To(Equal("account_not_found"))
		Expect(emails.all()).To(BeEmpty())
	})

	It("refuses a second usable link to the same address unless asked to replace it", func() {
		first, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})

		resp, raw := call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
		var conflict struct {
			Error    string `json:"error"`
			InviteID string `json:"inviteId"`
		}
		Expect(json.Unmarshal(raw, &conflict)).To(Succeed())
		Expect(conflict.Error).To(Equal("pending_invite_exists"))
		Expect(conflict.InviteID).To(Equal(first.ID))

		// Another platform, or no address, is a different link.
		create(ownerCookie, fiber.Map{"platform": "facebook", "recipientEmail": "anna@example.com"})
		create(ownerCookie, fiber.Map{"platform": "linkedin"})

		second, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replace": true})
		Expect(second.ID).NotTo(Equal(first.ID))
		statuses := map[string]string{}
		for _, it := range list("") {
			statuses[it.ID] = it.Status
		}
		Expect(statuses[first.ID]).To(Equal(models.ConnectInviteRevoked))
		Expect(statuses[second.ID]).To(Equal(models.ConnectInvitePending))
	})

	It("copies a link again until it is revoked", func() {
		inv, link := create(ownerCookie, fiber.Map{"platform": "linkedin"})
		resp, raw := call(ownerCookie, "GET", "/"+inv.ID+"/link", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(string(raw)).To(ContainSubstring(link))

		resp, _ = call(ownerCookie, "POST", "/"+inv.ID+"/revoke", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		resp, raw = call(ownerCookie, "GET", "/"+inv.ID+"/link", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
		Expect(errorOf(raw)).To(Equal("link_unavailable"))

		// Revoking again is a no-op.
		resp, _ = call(ownerCookie, "POST", "/"+inv.ID+"/revoke", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
	})

	It("extends from the later of now and the expiry, at most 30 days out", func() {
		short, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "expiresInDays": 1})
		resp, raw := call(ownerCookie, "POST", "/"+short.ID+"/extend", fiber.Map{"days": 7})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
		var out struct {
			Invite connectInviteJSON `json:"invite"`
		}
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		Expect(time.Until(out.Invite.ExpiresAt)).To(BeNumerically("~", 8*24*time.Hour, time.Minute))

		long, _ := create(ownerCookie, fiber.Map{"platform": "facebook", "expiresInDays": 30})
		resp, raw = call(ownerCookie, "POST", "/"+long.ID+"/extend", fiber.Map{"days": 7})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		Expect(time.Until(out.Invite.ExpiresAt)).To(BeNumerically("~", 30*24*time.Hour, time.Minute))

		// An expired link becomes usable again.
		_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Hour)).Where("id = ?", short.ID).Exec(ctx)
		Expect(err).NotTo(HaveOccurred())
		resp, raw = call(ownerCookie, "POST", "/"+short.ID+"/extend", fiber.Map{"days": 1})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		Expect(out.Invite.Status).To(Equal(models.ConnectInvitePending))
		Expect(time.Until(out.Invite.ExpiresAt)).To(BeNumerically("~", 24*time.Hour, time.Minute))

		resp, _ = call(ownerCookie, "POST", "/"+short.ID+"/extend", fiber.Map{"days": 31})
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
	})

	It("resends to the recipient and refuses a link with no address", func() {
		inv, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		resp, _ := call(ownerCookie, "POST", "/"+inv.ID+"/resend", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
		sent := emails.all()
		Expect(sent).To(HaveLen(2))
		Expect(sent[1].Send).To(Equal(2))
		Expect(sent[1].ConnectURL).To(Equal(sent[0].ConnectURL))

		bare, _ := create(ownerCookie, fiber.Map{"platform": "facebook"})
		resp, raw := call(ownerCookie, "POST", "/"+bare.ID+"/resend", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
		Expect(errorOf(raw)).To(Equal("no_email"))
	})

	It("keeps one usable link per recipient when extending revives an expired one", func() {
		expire := func(id string) {
			GinkgoHelper()
			_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Hour)).Where("id = ?", id).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		first, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		expire(first.ID)
		second, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})

		resp, raw := call(ownerCookie, "POST", "/"+first.ID+"/extend", fiber.Map{"days": 7})
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict), string(raw))
		var conflict struct {
			Error    string `json:"error"`
			InviteID string `json:"inviteId"`
		}
		Expect(json.Unmarshal(raw, &conflict)).To(Succeed())
		Expect(conflict.Error).To(Equal("pending_invite_exists"))
		Expect(conflict.InviteID).To(Equal(second.ID))

		// With the other link gone, the expired one revives, and a dismissed
		// one is listed again.
		resp, _ = call(ownerCookie, "POST", "/"+second.ID+"/revoke", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		resp, _ = call(ownerCookie, "DELETE", "/"+first.ID, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
		resp, raw = call(ownerCookie, "POST", "/"+first.ID+"/extend", fiber.Map{"days": 7})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
		statuses := map[string]string{}
		for _, it := range list("") {
			statuses[it.ID] = it.Status
		}
		Expect(statuses).To(HaveKeyWithValue(first.ID, models.ConnectInvitePending))
	})

	It("lets only one of two concurrent creates for a recipient through", func() {
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i := range codes {
			wg.Go(func() {
				defer GinkgoRecover()
				resp, _ := call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
				codes[i] = resp.StatusCode
			})
		}
		wg.Wait()
		Expect(codes).To(ConsistOf(fiber.StatusCreated, fiber.StatusConflict))
	})

	It("adds up concurrent extensions", func() {
		inv, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "expiresInDays": 1})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				defer GinkgoRecover()
				resp, raw := call(ownerCookie, "POST", "/"+inv.ID+"/extend", fiber.Map{"days": 7})
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
			})
		}
		wg.Wait()
		var stored models.ConnectInvite
		Expect(db.NewSelect().Model(&stored).Where("id = ?", inv.ID).Scan(ctx)).To(Succeed())
		Expect(time.Until(stored.ExpiresAt)).To(BeNumerically("~", 15*24*time.Hour, time.Minute))
		events, err := repository.NewConnectInviteRepository(db).ListEvents(ctx, models.DefaultTenantID, inv.ID)
		Expect(err).NotTo(HaveOccurred())
		extended := 0
		for _, e := range events {
			if e.Type == models.ConnectInviteEventExtended {
				extended++
			}
		}
		Expect(extended).To(Equal(2))
	})

	It("dismisses only revoked or expired links", func() {
		inv, _ := create(ownerCookie, fiber.Map{"platform": "linkedin"})
		resp, raw := call(ownerCookie, "DELETE", "/"+inv.ID, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
		Expect(errorOf(raw)).To(Equal("link_not_closed"))

		resp, _ = call(ownerCookie, "POST", "/"+inv.ID+"/revoke", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		resp, _ = call(ownerCookie, "DELETE", "/"+inv.ID, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))

		Expect(list("")).To(BeEmpty())
		Expect(list("?include=all")).To(HaveLen(1))

		resp, _ = call(ownerCookie, "DELETE", "/unknown-id", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
	})

	Context("on a workspace at its connected-accounts limit", func() {
		var trialCookie *http.Cookie

		BeforeEach(func() {
			now := time.Now().UTC()
			_, err := db.NewInsert().Model(&models.Tenant{
				ID: trialTenantID, Name: "Bloom Coffee", Slug: "bloom-coffee-ci", TierID: "trial", CreatedAt: now, UpdatedAt: now,
			}).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			hash, err := models.HashPassword("trial-password")
			Expect(err).NotTo(HaveOccurred())
			_, err = db.NewInsert().Model(&models.Account{ID: "ci-trial-owner", Email: "lumen@example.com", PasswordHash: hash, Name: "Lumen Owner"}).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			_, err = db.NewInsert().Model(&models.User{ID: "ci-trial-owner", AccountID: "ci-trial-owner", TenantID: trialTenantID, Name: "Lumen Owner", Email: "lumen@example.com", Role: models.RoleOwner}).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			trialCookie = loginCookie(app, "lumen@example.com", "trial-password")

			tctx := tenantctx.With(ctx, trialTenantID)
			Expect(store.Set(tctx, zernio.SettingProfileID, "p_trial")).To(Succeed())
			_, err = db.NewInsert().Model(&models.SocialAccount{
				TenantScoped: models.TenantScoped{TenantID: trialTenantID},
				ID:           "acc_bloom_li", Platform: "linkedin", ProfileID: "p_trial",
				Username: "bloomcoffee", DisplayName: "Bloom Coffee", IsActive: true, RawJSON: "{}",
				ConnectedAt: now, LastSyncedAt: now,
			}).Exec(tctx)
			Expect(err).NotTo(HaveOccurred())
			accountCount.Store(2) // trial allows 2
		})

		It("refuses a new connect link with 402", func() {
			resp, raw := call(trialCookie, "POST", "", fiber.Map{"platform": "facebook"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusPaymentRequired), string(raw))
		})

		It("still makes a reconnect link, which renews an account in place", func() {
			inv, _ := create(trialCookie, fiber.Map{"platform": "linkedin", "reconnectAccountId": "acc_bloom_li"})
			Expect(inv.Kind).To(Equal(models.ConnectInviteKindReconnect))
			Expect(inv.ReconnectAccount).NotTo(BeNil())
			Expect(inv.ReconnectAccount.Name).To(Equal("Bloom Coffee"))
		})

		It("only reconnects an account on the link's platform", func() {
			resp, raw := call(trialCookie, "POST", "", fiber.Map{"platform": "facebook", "reconnectAccountId": "acc_bloom_li"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			Expect(errorOf(raw)).To(Equal("account_not_found"))
		})

		It("keeps each workspace's links to itself", func() {
			inv, _ := create(ownerCookie, fiber.Map{"platform": "linkedin"})
			resp, _ := call(trialCookie, "GET", "/"+inv.ID, nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			resp, _ = call(trialCookie, "POST", "/"+inv.ID+"/revoke", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			Expect(list("")).To(HaveLen(1))
		})
	})
})
