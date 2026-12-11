package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

var _ = Describe("FeedbackHandler", Ordered, func() {
	var (
		app        *fiber.App
		db         *bun.DB
		ann, bob   *http.Cookie
		annAccount string
	)

	BeforeAll(func() {
		db = mustOpenTestDBWithMigrations()
	})

	login := func(email, password string) *http.Cookie {
		GinkgoHelper()
		body, _ := json.Marshal(fiber.Map{"email": email, "password": password})
		req := httptest.NewRequest("POST", "/api/sessions", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		return resp.Cookies()[0]
	}

	BeforeEach(func() {
		app = fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
			code := fiber.StatusInternalServerError
			if e, ok := err.(*fiber.Error); ok {
				code = e.Code
			}
			return c.Status(code).JSON(fiber.Map{"error": err.Error()})
		}})
		userRepo := repository.NewUserRepository(db)
		sessionRepo := repository.NewSessionRepository(db)
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		svc := feedback.New(repository.NewFeedbackRepository(db), userRepo, "1.2.3")
		handlers.NewFeedbackHandler(svc, nil, false, nil, auth).Register(app)

		annAccount = seedTenantUser(db, "Ann", "ann@example.com", "ann-password").AccountID
		seedTenantUser(db, "Bob", "bob@example.com", "bob-password")
		ann = login("ann@example.com", "ann-password")
		bob = login("bob@example.com", "bob-password")
	})

	AfterEach(func() {
		ctx := context.Background()
		for _, tbl := range []string{"feedback_messages", "feedback_events", "feedback_attachments", "feedback", "sessions", "users", "accounts"} {
			_, _ = db.NewDelete().TableExpr(tbl).Where("1 = 1").Exec(ctx)
		}
	})

	do := func(cookie *http.Cookie, method, path string, body any) (*http.Response, map[string]any) {
		GinkgoHelper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "feedback-test")
		req.AddCookie(cookie)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if len(raw) > 0 {
			Expect(json.Unmarshal(raw, &out)).To(Succeed(), string(raw))
		}
		return resp, out
	}

	send := func(cookie *http.Cookie, body fiber.Map) map[string]any {
		GinkgoHelper()
		resp, out := do(cookie, "POST", "/api/feedback", body)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
		return out
	}

	It("serves the form's limits", func() {
		resp, out := do(ann, "GET", "/api/feedback/config", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(out["max_files"]).To(BeEquivalentTo(5))
		Expect(out["max_file_bytes"]).To(BeEquivalentTo(10 << 20))
		Expect(out["accepted_types"]).To(ContainElements("image/png", "video/mp4", "application/pdf"))
		Expect(out["accepted_types"]).NotTo(ContainElement("image/svg+xml"))
		Expect(out["assistant_thumbs"]).To(BeTrue())
	})

	It("creates an item with a display id and stamped context", func() {
		out := send(ann, fiber.Map{
			"type": "bug", "message": "The calendar jumps",
			"details": fiber.Map{"expected": "It stays"},
			"context": fiber.Map{"route": "/calendar", "post_id": "nope", "include_post": true},
		})
		Expect(out["display_id"]).To(MatchRegexp(`^FB-\d+$`))
		Expect(out["status"]).To(Equal("new"))
		Expect(out["status_label"]).To(Equal("Received"))

		var f models.Feedback
		Expect(db.NewSelect().Model(&f).Where("fb.id = ?", out["id"]).Scan(tenantCtx())).To(Succeed())
		Expect(f.AccountID).To(Equal(annAccount))
		Expect(f.AuthorName).To(Equal("Ann"))
		Expect(f.Context["api_version"]).To(Equal("1.2.3"))
		Expect(f.Context["user_agent"]).To(Equal("feedback-test"))
		Expect(f.Context["route"]).To(Equal("/calendar"))
		Expect(f.Context).NotTo(HaveKey("post_id"))
	})

	It("refuses invalid feedback with the field", func() {
		resp, out := do(ann, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "x", "rating": 4})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(out["code"]).To(Equal("invalid_feedback"))
		Expect(out["field"]).To(Equal("rating"))

		resp, out = do(ann, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "x", "source": "assistant"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(out["field"]).To(Equal("source"))

		resp, out = do(ann, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "x", "attachment_ids": []string{"missing"}})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(out["code"]).To(Equal("attachment_invalid"))

		resp, out = do(ann, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "x",
			"context": fiber.Map{"route": strings.Repeat("r", 40000)}})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(out["code"]).To(Equal("context_too_large"))
	})

	It("limits creates per user", func() {
		for range 10 {
			send(ann, fiber.Map{"type": "idea", "message": "more"})
		}
		resp, out := do(ann, "POST", "/api/feedback", fiber.Map{"type": "idea", "message": "one too many"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusTooManyRequests))
		Expect(out["code"]).To(Equal("rate_limited"))
		Expect(resp.Header.Get("Retry-After")).NotTo(BeEmpty())
		send(bob, fiber.Map{"type": "idea", "message": "bob is not limited"})
	})

	It("lists and reads only the caller's items, never internal notes", func() {
		mine := send(ann, fiber.Map{"type": "bug", "message": "First line\nmore"})
		theirs := send(bob, fiber.Map{"type": "idea", "message": "Bob's"})
		id := mine["id"].(string)
		ctx := tenantCtx()
		for _, m := range []*models.FeedbackMessage{
			{ID: "reply", FeedbackID: id, Body: "Looking into it", AuthorLabel: "Serhii · Ogen team"},
			{ID: "note", FeedbackID: id, Body: "internal only", Internal: true},
		} {
			_, err := db.NewInsert().Model(m).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := db.NewUpdate().Model((*models.Feedback)(nil)).Set("activity_at = now() + interval '1 minute'").
			Where("fb.id = ?", id).Exec(ctx)
		Expect(err).NotTo(HaveOccurred())

		resp, list := do(ann, "GET", "/api/feedback", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		items := list["items"].([]any)
		Expect(items).To(HaveLen(1))
		row := items[0].(map[string]any)
		Expect(row["title"]).To(Equal("First line"))
		Expect(row["reply_count"]).To(BeEquivalentTo(1))
		Expect(row["unread"]).To(BeTrue())
		Expect(list["next_cursor"]).To(BeNil())

		resp, detail := do(ann, "GET", "/api/feedback/"+id, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		timeline := detail["timeline"].([]any)
		Expect(timeline).To(HaveLen(1))
		Expect(timeline[0].(map[string]any)["body"]).To(Equal("Looking into it"))
		Expect(timeline[0].(map[string]any)["author_label"]).To(Equal("Serhii · Ogen team"))

		_, list = do(ann, "GET", "/api/feedback", nil)
		Expect(list["items"].([]any)[0].(map[string]any)["unread"]).To(BeFalse())

		resp, _ = do(ann, "GET", "/api/feedback/"+theirs["id"].(string), nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
	})

	It("pages with a cursor and filters by state", func() {
		for range 3 {
			send(ann, fiber.Map{"type": "question", "message": "q"})
		}
		_, page1 := do(ann, "GET", "/api/feedback?limit=2", nil)
		Expect(page1["items"]).To(HaveLen(2))
		cursor := page1["next_cursor"].(string)
		_, page2 := do(ann, "GET", "/api/feedback?limit=2&cursor="+cursor, nil)
		Expect(page2["items"]).To(HaveLen(1))
		Expect(page2["next_cursor"]).To(BeNil())
		_, whole := do(ann, "GET", "/api/feedback?limit=3", nil)
		Expect(whole["items"]).To(HaveLen(3))
		Expect(whole["next_cursor"]).To(BeNil())

		_, closed := do(ann, "GET", "/api/feedback?state=closed", nil)
		Expect(closed["items"]).To(BeEmpty())
		resp, out := do(ann, "GET", "/api/feedback?state=archived", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
		Expect(out["code"]).To(Equal("invalid_filter"))
		resp, out = do(ann, "GET", "/api/feedback?cursor=@@@", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusBadRequest))
		Expect(out["code"]).To(Equal("invalid_cursor"))
	})

	It("shows attached files, and purged ones without a link", func() {
		ctx := tenantCtx()
		for _, a := range []*models.FeedbackAttachment{
			{ID: "live", AccountID: annAccount, Kind: models.FeedbackAttachmentImage, Name: "a.png", MimeType: "image/png", SizeBytes: 3, S3Key: "k1"},
			{ID: "gone", AccountID: annAccount, Kind: models.FeedbackAttachmentFile, Name: "b.pdf", MimeType: "application/pdf", SizeBytes: 4, S3Key: "k2"},
		} {
			_, err := db.NewInsert().Model(a).Exec(ctx)
			Expect(err).NotTo(HaveOccurred())
		}
		out := send(ann, fiber.Map{"type": "bug", "message": "see files", "attachment_ids": []string{"live", "gone"}})
		_, err := db.NewUpdate().Model((*models.FeedbackAttachment)(nil)).Set("purged_at = now()").
			Where("fba.id = 'gone'").Exec(ctx)
		Expect(err).NotTo(HaveOccurred())

		_, detail := do(ann, "GET", "/api/feedback/"+out["id"].(string), nil)
		atts := detail["attachments"].([]any)
		Expect(atts).To(HaveLen(2))
		byID := map[string]map[string]any{}
		for _, a := range atts {
			m := a.(map[string]any)
			byID[m["id"].(string)] = m
		}
		Expect(byID["gone"]["purged"]).To(BeTrue())
		Expect(byID["gone"]["url"]).To(BeNil())
		Expect(byID["live"]["purged"]).To(BeFalse())

		resp, again := do(bob, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "steal", "attachment_ids": []string{"live"}})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(again["code"]).To(Equal("attachment_invalid"))
	})
})
