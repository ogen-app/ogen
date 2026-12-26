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
	"net/url"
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
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// fakeInviteEmails records the connect-link emails queued: links to their
// recipients, and results to their creators.
type fakeInviteEmails struct {
	mu      sync.Mutex
	sent    []models.ConnectInviteEmail
	results []models.ConnectInviteResultEmail
	// failResults makes queueing a result email fail.
	failResults bool
}

func (f *fakeInviteEmails) EnqueueConnectInviteResultEmailTx(_ context.Context, _ *sql.Tx, m models.ConnectInviteResultEmail) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failResults {
		return errors.New("outbox unavailable")
	}
	f.results = append(f.results, m)
	return nil
}

func (f *fakeInviteEmails) resultKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.results))
	for _, r := range f.results {
		keys = append(keys, r.Key)
	}
	return keys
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
		svc          *connectinvite.Service
	)
	ctx := context.Background()

	BeforeAll(func() { db = mustOpenTestDBWithMigrations() })

	BeforeEach(func() {
		stub = newZernioStub()
		emails = &fakeInviteEmails{}
		accountCount.Store(0)

		app = fiber.New(fiber.Config{
			ErrorHandler: quotaErrorHandler,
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

		svc = &connectinvite.Service{
			DB:         db,
			Invites:    repository.NewConnectInviteRepository(db),
			Accounts:   accountRepo,
			Tenants:    tenantRepo,
			Users:      userRepo,
			Sealer:     cipher,
			AppBaseURL: "https://app.example.com",
			Emails:     emails,
			Results:    emails,
			Notify:     notify.New(repository.NewNotificationRepository(db), nil),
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
		for _, tbl := range []string{"notifications", "zernio_connect_sessions", "connect_invite_events", "connect_invites", "social_accounts", "sessions", "users", "accounts"} {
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

	public := func(method, path string, body any) (*http.Response, []byte) {
		GinkgoHelper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			Expect(err).NotTo(HaveOccurred())
			rd = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, "/api/public/connect-invites/"+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := app.Test(req, 5000)
		Expect(err).NotTo(HaveOccurred())
		raw, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp, raw
	}

	tokenOf := func(link string) string {
		return strings.TrimPrefix(link, "https://app.example.com/connect/")
	}

	get := func(id string) connectInviteJSON {
		GinkgoHelper()
		resp, raw := call(ownerCookie, "GET", "/"+id, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
		var out struct {
			Invite connectInviteJSON `json:"invite"`
		}
		Expect(json.Unmarshal(raw, &out)).To(Succeed())
		return out.Invite
	}

	// notificationTypes lists the owner's notifications about link id.
	notificationTypes := func(id string) []string {
		GinkgoHelper()
		var rows []models.Notification
		Expect(db.NewSelect().Model(&rows).Where("entity_id = ?", id).Where("user_id = ?", owner.ID).OrderExpr("created_at").Scan(tenantCtx())).To(Succeed())
		types := make([]string, 0, len(rows))
		for _, n := range rows {
			types = append(types, n.Type)
		}
		return types
	}

	// result reads a link's done-page result: its status code and body.
	type resultJSON struct {
		Status        string `json:"status"`
		WorkspaceName string `json:"workspaceName"`
		Platform      string `json:"platform"`
		Accounts      []struct {
			Name     string `json:"name"`
			Username string `json:"username"`
		} `json:"accounts"`
	}
	result := func(link string) (int, resultJSON) {
		GinkgoHelper()
		resp, raw := public("GET", tokenOf(link)+"/result", nil)
		var out resultJSON
		if resp.StatusCode == fiber.StatusOK {
			Expect(json.Unmarshal(raw, &out)).To(Succeed())
		}
		return resp.StatusCode, out
	}

	// notificationData is the data of the owner's notification of typ about
	// link id.
	notificationData := func(id, typ string) map[string]any {
		GinkgoHelper()
		var n models.Notification
		Expect(db.NewSelect().Model(&n).Where("entity_id = ?", id).Where("type = ?", typ).Scan(tenantCtx())).To(Succeed())
		return n.Data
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

		second, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replaceInviteId": first.ID})
		Expect(second.ID).NotTo(Equal(first.ID))
		statuses := map[string]string{}
		for _, it := range list("") {
			statuses[it.ID] = it.Status
		}
		Expect(statuses[first.ID]).To(Equal(models.ConnectInviteRevoked))
		Expect(statuses[second.ID]).To(Equal(models.ConnectInvitePending))
	})

	It("replaces only the link the owner saw: one replaced since then is shown again, not revoked", func() {
		a, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		// Two owners both see the conflict for A; the first replaces it with B.
		b, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replaceInviteId": a.ID})

		resp, raw := call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replaceInviteId": a.ID})
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict), string(raw))
		var conflict struct {
			Error    string `json:"error"`
			InviteID string `json:"inviteId"`
		}
		Expect(json.Unmarshal(raw, &conflict)).To(Succeed())
		Expect(conflict.Error).To(Equal("pending_invite_exists"))
		Expect(conflict.InviteID).To(Equal(b.ID))

		statuses := map[string]string{}
		for _, it := range list("") {
			statuses[it.ID] = it.Status
		}
		Expect(statuses[b.ID]).To(Equal(models.ConnectInvitePending), "B is still usable")
		Expect(statuses).To(HaveLen(2), "no third link was made")
	})

	It("creates without revoking anything when the link to replace is no longer usable", func() {
		a, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		resp, _ := call(ownerCookie, "POST", "/"+a.ID+"/revoke", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))

		b, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replaceInviteId": a.ID})
		Expect(b.Status).To(Equal(models.ConnectInvitePending))
	})

	It("doesn't replace on the old bare replace flag", func() {
		a, _ := create(ownerCookie, fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com"})
		resp, raw := call(ownerCookie, "POST", "", fiber.Map{"platform": "linkedin", "recipientEmail": "anna@example.com", "replace": true})
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict), string(raw))
		Expect(string(raw)).To(ContainSubstring(a.ID))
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

		// Resend reports bounces; each goes on the link's timeline once, and
		// only a bounce of the latest email marks the link's email bounced.
		detail := func() string {
			GinkgoHelper()
			resp, raw := call(ownerCookie, "GET", "/"+inv.ID, nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			return string(raw)
		}
		Expect(svc.EmailBounced(tenantCtx(), models.DefaultTenantID, inv.ID, 1)).To(Succeed())
		Expect(svc.EmailBounced(tenantCtx(), models.DefaultTenantID, inv.ID, 1)).To(Succeed())
		Expect(detail()).To(ContainSubstring(`"emailStatus":"sent"`))
		Expect(strings.Count(detail(), `"type":"email_bounced"`)).To(Equal(1))
		Expect(svc.EmailBounced(tenantCtx(), models.DefaultTenantID, inv.ID, 2)).To(Succeed())
		Expect(detail()).To(ContainSubstring(`"emailStatus":"bounced"`))
		Expect(strings.Count(detail(), `"type":"email_bounced"`)).To(Equal(2))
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

	Context("used by the account's owner, without an Ogen login", func() {
		var (
			mu          sync.Mutex
			connectSeen []url.Values
		)

		// callbackFor is the sign-in callback Zernio would redirect to for
		// the latest link it handed out.
		lastSession := func() string {
			GinkgoHelper()
			mu.Lock()
			defer mu.Unlock()
			Expect(connectSeen).NotTo(BeEmpty())
			cb, err := url.Parse(connectSeen[len(connectSeen)-1].Get("redirect_url"))
			Expect(err).NotTo(HaveOccurred())
			return cb.Query().Get("ogen_cn")
		}

		callback := func(q url.Values) *http.Response {
			GinkgoHelper()
			resp, err := app.Test(httptest.NewRequest("GET", "/api/integrations/zernio/connect/callback?"+q.Encode(), nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusFound))
			return resp
		}

		start := func(token string) {
			GinkgoHelper()
			resp, raw := public("POST", token+"/start", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
			Expect(string(raw)).To(ContainSubstring("zernio.test/oauth"))
		}

		BeforeEach(func() {
			connectSeen = nil
			Expect(store.Set(tenantCtx(), zernio.SettingProfileID, "p_test")).To(Succeed())
			for _, platform := range []string{"twitter", "facebook", "linkedin"} {
				stub.handle("GET", "/connect/"+platform, func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					connectSeen = append(connectSeen, r.URL.Query())
					mu.Unlock()
					writeJSON(w, http.StatusOK, map[string]string{"authUrl": "https://zernio.test/oauth/" + platform})
				})
			}
		})

		It("previews the link without marking it opened, until the page says so", func() {
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter", "recipientName": "Anna Kovalenko", "note": "Hi Anna"})
			resp, raw := public("GET", tokenOf(link), nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
			var preview struct {
				SenderName         string `json:"senderName"`
				Platform           string `json:"platform"`
				Kind               string `json:"kind"`
				RecipientFirstName string `json:"recipientFirstName"`
				Note               string `json:"note"`
			}
			Expect(json.Unmarshal(raw, &preview)).To(Succeed())
			Expect(preview.SenderName).To(Equal("Dana Reyes"))
			Expect(preview.Platform).To(Equal("twitter"))
			Expect(preview.Kind).To(Equal(models.ConnectInviteKindConnect))
			Expect(preview.RecipientFirstName).To(Equal("Anna"))
			Expect(preview.Note).To(Equal("Hi Anna"))
			Expect(get(inv.ID).Status).To(Equal(models.ConnectInvitePending))

			resp, _ = public("POST", tokenOf(link)+"/opened", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
			resp, _ = public("POST", tokenOf(link)+"/opened", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
			Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteOpened))
			events, err := repository.NewConnectInviteRepository(db).ListEvents(ctx, models.DefaultTenantID, inv.ID)
			Expect(err).NotTo(HaveOccurred())
			opened := 0
			for _, e := range events {
				if e.Type == models.ConnectInviteEventOpened {
					opened++
				}
			}
			Expect(opened).To(Equal(1))
		})

		It("answers the same 410 for every link that can't be used", func() {
			resp, raw := public("GET", "not-a-token", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
			Expect(errorOf(raw)).To(Equal("link_unavailable"))

			revoked, revokedLink := create(ownerCookie, fiber.Map{"platform": "twitter"})
			call(ownerCookie, "POST", "/"+revoked.ID+"/revoke", nil)
			expired, expiredLink := create(ownerCookie, fiber.Map{"platform": "facebook"})
			_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Minute)).Where("id = ?", expired.ID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())

			for _, link := range []string{revokedLink, expiredLink} {
				for _, req := range [][2]string{{"GET", ""}, {"POST", "/opened"}, {"POST", "/start"}, {"GET", "/pending/x"}} {
					resp, raw := public(req[0], tokenOf(link)+req[1], nil)
					Expect(resp.StatusCode).To(Equal(fiber.StatusGone), req[0]+" "+req[1])
					Expect(errorOf(raw)).To(Equal("link_unavailable"))
				}
			}
		})

		It("connects an account and closes the link, which then can't be used again", func() {
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter", "recipientName": "Anna Kovalenko"})
			code, _ := result(link)
			Expect(code).To(Equal(fiber.StatusGone)) // nothing to show before a sign-in ends
			start(tokenOf(link))
			cn := lastSession()
			sess, err := repository.NewZernioConnectSessionRepository(db).GetLive(ctx, cn, time.Now())
			Expect(err).NotTo(HaveOccurred())
			Expect(sess.InviteID).To(Equal(inv.ID))

			resp := callback(url.Values{"ogen_cn": {cn}, "profileId": {"p_test"}, "accountId": {"acc_x1"}, "username": {"bloomcoffee"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "/done"))

			got := get(inv.ID)
			Expect(got.Status).To(Equal(models.ConnectInviteConnected))
			var stored models.ConnectInvite
			Expect(db.NewSelect().Model(&stored).Where("id = ?", inv.ID).Scan(ctx)).To(Succeed())
			Expect(stored.SocialAccountID).To(Equal("acc_x1"))
			Expect(stored.AccountDisplay.Username).To(Equal("bloomcoffee"))
			Expect(stored.UsedAt).NotTo(BeNil())

			resp, _ = public("POST", tokenOf(link)+"/start", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusGone))

			// The creator is told, in the app and by email, with the names the
			// app words the notification from.
			Expect(notificationTypes(inv.ID)).To(Equal([]string{connectinvite.NotifyConnected}))
			Expect(emails.resultKeys()).To(Equal([]string{"connect_invite_connected:" + inv.ID}))
			Expect(notificationData(inv.ID, connectinvite.NotifyConnected)).To(SatisfyAll(
				HaveKeyWithValue("platform", "twitter"),
				HaveKeyWithValue("recipient_name", "Anna Kovalenko"),
				HaveKeyWithValue("account_name", "bloomcoffee"),
			))

			// The done page reads how it ended, without a cookie, for 15 minutes.
			code, res := result(link)
			Expect(code).To(Equal(fiber.StatusOK))
			Expect(res.Status).To(Equal(models.ConnectInviteConnected))
			Expect(res.Platform).To(Equal("twitter"))
			Expect(res.WorkspaceName).NotTo(BeEmpty())
			Expect(res.Accounts).To(HaveLen(1))
			Expect(res.Accounts[0].Username).To(Equal("bloomcoffee"))
			_, err = db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("used_at = ?", time.Now().Add(-16*time.Minute)).Where("id = ?", inv.ID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			code, _ = result(link)
			Expect(code).To(Equal(fiber.StatusGone))
		})

		It("records an outcome even when telling the creator fails, and the sweep tells them once", func() {
			pending := func(id string) int {
				GinkgoHelper()
				n, err := repository.CountRows(ctx, db.NewSelect().Model((*models.ConnectInviteEvent)(nil)).Where("invite_id = ?", id).Where("notice_pending"))
				Expect(err).NotTo(HaveOccurred())
				return n
			}
			day := time.Now().UTC().Format(time.DateOnly)

			// A connect, with the result email failing to queue.
			connected, link := create(ownerCookie, fiber.Map{"platform": "twitter"})
			start(tokenOf(link))
			emails.failResults = true
			resp := callback(url.Values{"ogen_cn": {lastSession()}, "accountId": {"acc_x2"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "/done"))
			Expect(get(connected.ID).Status).To(Equal(models.ConnectInviteConnected))
			Expect(notificationTypes(connected.ID)).To(BeEmpty())
			Expect(pending(connected.ID)).To(Equal(1))

			// A failure the recipient can fix, the same way.
			failed, failedLink := create(ownerCookie, fiber.Map{"platform": "facebook"})
			start(tokenOf(failedLink))
			resp = callback(url.Values{"ogen_cn": {lastSession()}, "error": {"access_denied"}, "is_user_fixable": {"true"}})
			Expect(resp.Header.Get("Location")).To(Equal(failedLink + "?error=cancelled"))
			start(tokenOf(failedLink))
			resp = callback(url.Values{"ogen_cn": {lastSession()}, "error": {"reconnect_account_mismatch"}})
			Expect(resp.Header.Get("Location")).To(Equal(failedLink + "?error=wrong_account"))
			Expect(get(failed.ID).Status).To(Equal(models.ConnectInviteFailed))
			Expect(notificationTypes(failed.ID)).To(BeEmpty())
			Expect(pending(failed.ID)).To(Equal(1))
			Expect(emails.resultKeys()).To(BeEmpty())

			// Once the outbox works again, the sweep tells the creator once.
			emails.failResults = false
			Expect(svc.Sweep(ctx)).To(Succeed())
			Expect(svc.Sweep(ctx)).To(Succeed())
			Expect(notificationTypes(connected.ID)).To(Equal([]string{connectinvite.NotifyConnected}))
			Expect(notificationTypes(failed.ID)).To(Equal([]string{connectinvite.NotifyFailed}))
			Expect(emails.resultKeys()).To(ConsistOf(
				"connect_invite_connected:"+connected.ID,
				"connect_invite_failed:"+failed.ID+":"+day,
			))
			Expect(pending(connected.ID) + pending(failed.ID)).To(BeZero())
		})

		It("reconnects the named account and reports a sign-in as someone else", func() {
			now := time.Now().UTC()
			_, err := db.NewInsert().Model(&models.SocialAccount{
				TenantScoped: models.TenantScoped{TenantID: models.DefaultTenantID},
				ID:           "acc_lumen_x", Platform: "twitter", ProfileID: "p_test",
				Username: "lumen", DisplayName: "Lumen Studio", IsActive: true, RawJSON: "{}",
				ConnectedAt: now, LastSyncedAt: now,
			}).Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter", "reconnectAccountId": "acc_lumen_x", "recipientName": "Anna", "recipientEmail": "anna@example.com"})

			resp, raw := public("GET", tokenOf(link), nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(string(raw)).To(ContainSubstring(`"reconnectAccount":{"name":"Lumen Studio"`))

			start(tokenOf(link))
			mu.Lock()
			Expect(connectSeen[len(connectSeen)-1].Get("reconnectAccountId")).To(Equal("acc_lumen_x"))
			mu.Unlock()

			resp = callback(url.Values{"ogen_cn": {lastSession()}, "error": {"reconnect_account_mismatch"}, "platform": {"twitter"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "?error=wrong_account"))
			got := get(inv.ID)
			Expect(got.Status).To(Equal(models.ConnectInviteFailed))

			// The creator hears about a failure the account's owner can fix,
			// once a day; a cancelled sign-in isn't worth telling.
			Expect(notificationTypes(inv.ID)).To(Equal([]string{connectinvite.NotifyFailed}))
			start(tokenOf(link))
			callback(url.Values{"ogen_cn": {lastSession()}, "error": {"reconnect_account_mismatch"}})
			start(tokenOf(link))
			resp = callback(url.Values{"ogen_cn": {lastSession()}, "error": {"access_denied"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "?error=cancelled"))
			Expect(notificationTypes(inv.ID)).To(Equal([]string{connectinvite.NotifyFailed}))
			Expect(emails.resultKeys()).To(Equal([]string{"connect_invite_failed:" + inv.ID + ":" + time.Now().UTC().Format(time.DateOnly)}))

			// A failed link can be tried again.
			start(tokenOf(link))
			resp = callback(url.Values{"ogen_cn": {lastSession()}, "accountId": {"acc_lumen_x"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "/done"))
			Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteConnected))

			// The renewed account records the link it came through.
			var account models.SocialAccount
			Expect(db.NewSelect().Model(&account).Where("sa.id = ?", "acc_lumen_x").Scan(tenantCtx())).To(Succeed())
			Expect(account.ConnectedViaInviteID).To(Equal(inv.ID))

			// Owners see which link connected it, and who it went to; members
			// don't.
			listAccounts := func(cookie *http.Cookie) map[string]any {
				GinkgoHelper()
				req := httptest.NewRequest("GET", "/api/integrations/zernio/accounts", nil)
				req.AddCookie(cookie)
				resp, err := app.Test(req)
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
				var out struct {
					Accounts []map[string]any `json:"accounts"`
				}
				Expect(json.NewDecoder(resp.Body).Decode(&out)).To(Succeed())
				for _, a := range out.Accounts {
					if a["id"] == "acc_lumen_x" {
						return a
					}
				}
				Fail("acc_lumen_x not listed")
				return nil
			}
			Expect(listAccounts(ownerCookie)["connectedVia"]).To(SatisfyAll(
				HaveKeyWithValue("inviteId", inv.ID),
				HaveKeyWithValue("recipientEmail", "anna@example.com"),
				HaveKeyWithValue("recipientName", "Anna"),
				HaveKey("connectedAt"),
			))
			Expect(listAccounts(memberCookie)).To(HaveKeyWithValue("connectedVia", BeNil()))
		})

		It("tells the creator once that a link expired unused", func() {
			expired, _ := create(ownerCookie, fiber.Map{"platform": "twitter", "recipientName": "Anna"})
			_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Minute)).Where("id = ?", expired.ID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			// A revoked link that ran out isn't "expired unused".
			revoked, _ := create(ownerCookie, fiber.Map{"platform": "facebook"})
			call(ownerCookie, "POST", "/"+revoked.ID+"/revoke", nil)
			_, err = db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Minute)).Where("id = ?", revoked.ID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())

			Expect(svc.Sweep(ctx)).To(Succeed())
			Expect(svc.Sweep(ctx)).To(Succeed())
			Expect(notificationTypes(expired.ID)).To(Equal([]string{connectinvite.NotifyExpired}))
			Expect(notificationTypes(revoked.ID)).To(BeEmpty())

			// Extended and run out again, it gets a second notice, even with the
			// first still unread.
			resp, _ := call(ownerCookie, "POST", "/"+expired.ID+"/extend", fiber.Map{"days": 1})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			_, err = db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-30*time.Second)).Where("id = ?", expired.ID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(svc.Sweep(ctx)).To(Succeed())
			Expect(notificationTypes(expired.ID)).To(Equal([]string{connectinvite.NotifyExpired, connectinvite.NotifyExpired}))
		})

		Context("on a platform where one sign-in reaches several pages", func() {
			var selects atomic.Int32

			BeforeEach(func() {
				selects.Store(0)
				now := time.Now().UTC()
				_, err := db.NewInsert().Model(&models.SocialAccount{
					TenantScoped: models.TenantScoped{TenantID: models.DefaultTenantID},
					ID:           "acc_fb_bloom", Platform: "facebook", ProfileID: "p_test",
					Username: "bloom", DisplayName: "Bloom Coffee", IsActive: true, RawJSON: `{"_id":"acc_fb_bloom","platformUserId":"page_bloom"}`,
					ConnectedAt: now, LastSyncedAt: now,
				}).Exec(tenantCtx())
				Expect(err).NotTo(HaveOccurred())
				stub.handle("GET", "/connect/facebook/select-page", func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, http.StatusOK, map[string]any{"pages": []map[string]string{
						{"id": "page_bloom", "name": "Bloom Coffee"},
						{"id": "page_lumen", "name": "Lumen Studio"},
					}})
				})
				stub.handle("POST", "/connect/facebook/select-page", func(w http.ResponseWriter, r *http.Request) {
					selects.Add(1)
					time.Sleep(150 * time.Millisecond)
					writeJSON(w, http.StatusOK, map[string]any{"account": map[string]string{"accountId": "acc_fb_new"}})
				})
			})

			pick := func(link string) string {
				GinkgoHelper()
				start(tokenOf(link))
				cn := lastSession()
				resp := callback(url.Values{"ogen_cn": {cn}, "step": {"select_page"}, "tempToken": {"tt"}, "connect_token": {"ct"}, "userProfile": {`{"id":"u1"}`}})
				Expect(resp.Header.Get("Location")).To(Equal(link + "/choose?c=" + cn))
				return cn
			}

			It("lets the recipient pick a page the workspace doesn't have yet", func() {
				inv, link := create(ownerCookie, fiber.Map{"platform": "facebook"})
				cn := pick(link)

				resp, raw := public("GET", tokenOf(link)+"/pending/"+cn, nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
				var pending struct {
					Options []struct {
						ID               string `json:"id"`
						AlreadyConnected bool   `json:"alreadyConnected"`
					} `json:"options"`
				}
				Expect(json.Unmarshal(raw, &pending)).To(Succeed())
				Expect(pending.Options).To(HaveLen(2))
				Expect(pending.Options[0].AlreadyConnected).To(BeTrue())
				Expect(pending.Options[1].AlreadyConnected).To(BeFalse())
				Expect(string(raw)).To(ContainSubstring(`"signedInAs":null`)) // the profile named nobody

				resp, raw = public("POST", tokenOf(link)+"/pending/"+cn+"/select", fiber.Map{"targetId": "page_bloom"})
				Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
				Expect(errorOf(raw)).To(Equal("already_connected"))

				resp, raw = public("POST", tokenOf(link)+"/pending/"+cn+"/select", fiber.Map{"targetId": "page_lumen"})
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
				Expect(string(raw)).To(ContainSubstring(link + "/done"))
				Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteConnected))

				var stored models.ConnectInvite
				Expect(db.NewSelect().Model(&stored).Where("id = ?", inv.ID).Scan(ctx)).To(Succeed())
				Expect(stored.SocialAccountID).To(Equal("acc_fb_new"))
				Expect(stored.AccountDisplay.Name).To(Equal("Lumen Studio"))
			})

			It("tells the done page which pages were already connected, and the picker who signed in", func() {
				_, link := create(ownerCookie, fiber.Map{"platform": "facebook"})

				// Two pages and a named profile: the picker says who signed in.
				start(tokenOf(link))
				cn := lastSession()
				callback(url.Values{"ogen_cn": {cn}, "step": {"select_page"}, "tempToken": {"tt"}, "connect_token": {"ct"}, "userProfile": {`{"id":"u1","name":"Dana Reyes","username":"dana.r"}`}})
				resp, raw := public("GET", tokenOf(link)+"/pending/"+cn, nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
				Expect(string(raw)).To(ContainSubstring(`"signedInAs":{"name":"Dana Reyes","username":"dana.r"}`))

				// Only the page the workspace has: done?already=1, and the done
				// page names it while the link stays open.
				stub.handle("GET", "/connect/facebook/select-page", func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, http.StatusOK, map[string]any{"pages": []map[string]string{{"id": "page_bloom", "name": "Bloom Coffee"}}})
				})
				start(tokenOf(link))
				resp = callback(url.Values{"ogen_cn": {lastSession()}, "step": {"select_page"}, "tempToken": {"tt"}, "connect_token": {"ct"}})
				Expect(resp.Header.Get("Location")).To(Equal(link + "/done?already=1"))
				code, res := result(link)
				Expect(code).To(Equal(fiber.StatusOK))
				Expect(res.Status).To(Equal(models.ConnectInviteEventAlreadyConnected))
				Expect(res.Accounts).To(HaveLen(1))
				Expect(res.Accounts[0].Name).To(Equal("Bloom Coffee"))

				// A new sign-in replaces that result.
				start(tokenOf(link))
				code, _ = result(link)
				Expect(code).To(Equal(fiber.StatusGone))
			})

			It("lets a reconnect link renew the page it names", func() {
				inv, link := create(ownerCookie, fiber.Map{"platform": "facebook", "reconnectAccountId": "acc_fb_bloom"})
				cn := pick(link)

				resp, raw := public("GET", tokenOf(link)+"/pending/"+cn, nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
				var pending struct {
					Options []struct {
						ID               string `json:"id"`
						AlreadyConnected bool   `json:"alreadyConnected"`
					} `json:"options"`
				}
				Expect(json.Unmarshal(raw, &pending)).To(Succeed())
				Expect(pending.Options).To(HaveLen(2))
				Expect(pending.Options[0].ID).To(Equal("page_bloom"))
				Expect(pending.Options[0].AlreadyConnected).To(BeFalse())

				resp, raw = public("POST", tokenOf(link)+"/pending/"+cn+"/select", fiber.Map{"targetId": "page_bloom"})
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
				Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteConnected))
				Expect(selects.Load()).To(Equal(int32(1)))
			})

			It("connects at most one account when two picks race", func() {
				inv, link := create(ownerCookie, fiber.Map{"platform": "facebook"})
				first := pick(link)
				second := pick(link)

				codes := make([]int, 2)
				var wg sync.WaitGroup
				for i, cn := range []string{first, second} {
					wg.Go(func() {
						defer GinkgoRecover()
						resp, _ := public("POST", tokenOf(link)+"/pending/"+cn+"/select", fiber.Map{"targetId": "page_lumen"})
						codes[i] = resp.StatusCode
					})
				}
				wg.Wait()
				Expect(codes).To(ConsistOf(fiber.StatusOK, fiber.StatusGone))
				Expect(selects.Load()).To(Equal(int32(1)))
				Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteConnected))
			})

			It("refuses to finish a link revoked mid-flow", func() {
				inv, link := create(ownerCookie, fiber.Map{"platform": "facebook"})
				cn := pick(link)
				resp, _ := call(ownerCookie, "POST", "/"+inv.ID+"/revoke", nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK))

				resp, _ = public("GET", tokenOf(link)+"/pending/"+cn, nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
				resp, _ = public("POST", tokenOf(link)+"/pending/"+cn+"/select", fiber.Map{"targetId": "page_lumen"})
				Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
				Expect(selects.Load()).To(BeZero())
			})

			It("doesn't connect the only page once the link has expired", func() {
				stub.handle("GET", "/connect/facebook/select-page", func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, http.StatusOK, map[string]any{"pages": []map[string]string{{"id": "page_lumen", "name": "Lumen Studio"}}})
				})
				inv, link := create(ownerCookie, fiber.Map{"platform": "facebook"})
				start(tokenOf(link))
				cn := lastSession()
				_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).Set("expires_at = ?", time.Now().Add(-time.Minute)).Where("id = ?", inv.ID).Exec(ctx)
				Expect(err).NotTo(HaveOccurred())

				resp := callback(url.Values{"ogen_cn": {cn}, "step": {"select_page"}, "tempToken": {"tt"}, "connect_token": {"ct"}, "userProfile": {`{"id":"u1"}`}})
				Expect(resp.Header.Get("Location")).To(Equal(link))
				Expect(selects.Load()).To(BeZero())
				Expect(get(inv.ID).Status).To(Equal(models.ConnectInviteExpired))
			})

			It("keeps the signed-in picker out of a link's sign-in", func() {
				_, link := create(ownerCookie, fiber.Map{"platform": "facebook"})
				cn := pick(link)
				req := httptest.NewRequest("GET", "/api/integrations/zernio/connect/pending/"+cn, nil)
				req.AddCookie(ownerCookie)
				resp, err := app.Test(req)
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			})
		})

		It("hands a second start the sign-in already under way", func() {
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter"})
			urls := make([]string, 3)
			var wg sync.WaitGroup
			for i := range urls {
				wg.Go(func() {
					defer GinkgoRecover()
					resp, raw := public("POST", tokenOf(link)+"/start", nil)
					Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(raw))
					var out struct {
						ConnectURL string `json:"connectUrl"`
					}
					Expect(json.Unmarshal(raw, &out)).To(Succeed())
					urls[i] = out.ConnectURL
				})
			}
			wg.Wait()
			Expect(urls[1]).To(Equal(urls[0]))
			Expect(urls[2]).To(Equal(urls[0]))
			mu.Lock()
			Expect(connectSeen).To(HaveLen(1))
			mu.Unlock()
			n, err := repository.CountRows(ctx, db.NewSelect().Model((*models.ZernioConnectSession)(nil)).Where("invite_id = ?", inv.ID))
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(1))

			// Once that sign-in ends, a new start opens a fresh one.
			callback(url.Values{"ogen_cn": {lastSession()}, "error": {"access_denied"}})
			start(tokenOf(link))
			mu.Lock()
			Expect(connectSeen).To(HaveLen(2))
			mu.Unlock()
		})

		It("doesn't wait on a held link with a connection open, and answers 409 sign_in_busy past the wait", func() {
			svc.LockWait = 300 * time.Millisecond
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter"})
			tx, err := db.BeginTx(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = repository.NewConnectInviteRepository(db).LockTx(ctx, tx, models.DefaultTenantID, inv.ID)
			Expect(err).NotTo(HaveOccurred())

			resp, raw := public("POST", tokenOf(link)+"/start", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusConflict), string(raw))
			Expect(errorOf(raw)).To(Equal("sign_in_busy"))
			mu.Lock()
			Expect(connectSeen).To(BeEmpty())
			mu.Unlock()

			Expect(tx.Rollback()).To(Succeed())
			start(tokenOf(link))
		})

		It("records the account a sign-in creates after the link was revoked", func() {
			inv, link := create(ownerCookie, fiber.Map{"platform": "twitter"})
			start(tokenOf(link))
			cn := lastSession()
			resp, _ := call(ownerCookie, "POST", "/"+inv.ID+"/revoke", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))

			resp = callback(url.Values{"ogen_cn": {cn}, "accountId": {"acc_x9"}, "username": {"lumen"}})
			Expect(resp.Header.Get("Location")).To(Equal(link + "/done"))
			var stored models.ConnectInvite
			Expect(db.NewSelect().Model(&stored).Where("id = ?", inv.ID).Scan(ctx)).To(Succeed())
			Expect(stored.Status).To(Equal(models.ConnectInviteConnected))
			Expect(stored.SocialAccountID).To(Equal("acc_x9"))
		})

		It("throttles starts per IP", func() {
			for range 10 {
				resp, _ := public("POST", "unknown/start", nil)
				Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
			}
			resp, _ := public("POST", "unknown/start", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusTooManyRequests))
		})
	})

	Context("on a workspace at its connected-accounts limit", func() {
		var trialCookie *http.Cookie

		BeforeEach(func() {
			now := time.Now().UTC()
			seedTenantOwner(db, trialTenantID, "Bloom Coffee", "bloom-coffee-ci", "trial", "ci-trial-owner", "Lumen Owner", "lumen@example.com", "trial-password")
			trialCookie = loginCookie(app, "lumen@example.com", "trial-password")

			tctx := tenantctx.With(ctx, trialTenantID)
			Expect(store.Set(tctx, zernio.SettingProfileID, "p_trial")).To(Succeed())
			_, err := db.NewInsert().Model(&models.SocialAccount{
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

		It("refuses to start a new connect over the limit, and treats a suspended workspace's links as gone", func() {
			accountCount.Store(1)
			_, link := create(trialCookie, fiber.Map{"platform": "facebook"})
			accountCount.Store(2)
			resp, raw := public("POST", tokenOf(link)+"/start", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusPaymentRequired))
			Expect(errorOf(raw)).To(Equal("limit_reached"))

			_, err := db.NewUpdate().Model((*models.Tenant)(nil)).Set("status = ?", models.TenantStatusSuspended).Where("id = ?", trialTenantID).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
			resp, _ = public("GET", tokenOf(link), nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusGone))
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
