package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"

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
		annID      string
		store      *stubStorage
		images     *strippingImagePreparer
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
		feedbackRepo := repository.NewFeedbackRepository(db)
		svc := feedback.New(feedbackRepo, userRepo, "1.2.3").WithRatings(repository.NewAssistantRatingRepository(db))
		store = &stubStorage{objects: map[string][]byte{}}
		images = &strippingImagePreparer{fakeImagePreparer: &fakeImagePreparer{store: store}}
		handlers.NewFeedbackHandler(svc, store, false, nil, auth).
			WithAttachments(feedbackRepo, repository.NewPendingUploadRepository(db), images).Register(app)

		annUser := seedTenantUser(db, "Ann", "ann@example.com", "ann-password")
		annAccount, annID = annUser.AccountID, annUser.ID
		seedTenantUser(db, "Bob", "bob@example.com", "bob-password")
		ann = login("ann@example.com", "ann-password")
		bob = login("bob@example.com", "bob-password")
	})

	AfterEach(func() {
		ctx := context.Background()
		for _, tbl := range []string{"assistant_message_ratings", "feedback_prompt_states", "feedback_messages", "feedback_events",
			"feedback_attachments", "feedback", "assistant_messages", "pending_uploads", "sessions", "users", "accounts"} {
			_, _ = db.NewDelete().TableExpr(tbl).Where("1 = 1").Exec(ctx)
		}
		_, _ = db.NewRaw(`UPDATE feedback_settings SET assistant_thumbs = true,
			prompts = '{"first_post": true, "first_campaign": true, "day_14": false}'::jsonb`).Exec(ctx)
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
		Expect(list["counts"]).To(Equal(map[string]any{"all": 1.0, "open": 1.0, "closed": 0.0, "unread": 1.0}))

		resp, detail := do(ann, "GET", "/api/feedback/"+id, nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		timeline := detail["timeline"].([]any)
		Expect(timeline).To(HaveLen(1))
		Expect(timeline[0].(map[string]any)["body"]).To(Equal("Looking into it"))
		Expect(timeline[0].(map[string]any)["author_label"]).To(Equal("Serhii · Ogen team"))

		_, list = do(ann, "GET", "/api/feedback", nil)
		Expect(list["items"].([]any)[0].(map[string]any)["unread"]).To(BeFalse())
		Expect(list["counts"].(map[string]any)["unread"]).To(BeEquivalentTo(0))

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
		// Counts ignore the filter, so the chips keep every state's number.
		Expect(closed["counts"].(map[string]any)["open"]).To(BeEquivalentTo(3))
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
	Context("attachments", func() {
		presign := func(cookie *http.Cookie, name, ct string, size int) (string, string) {
			GinkgoHelper()
			resp, out := do(cookie, "POST", "/api/feedback/attachments/presign", fiber.Map{"filename": name, "content_type": ct, "size": size})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			Expect(out["method"]).To(Equal("PUT"))
			Expect(out["headers"]).To(HaveKeyWithValue("Content-Type", ct))
			key := strings.TrimPrefix(out["url"].(string), "https://pub.example.com/put/")
			return out["upload_id"].(string), key
		}

		It("strips an image's metadata, then binds it on send", func() {
			raw := jpegWithGPS()
			Expect(bytes.Contains(raw, []byte("GPSLatitude"))).To(BeTrue())
			id, key := presign(ann, "My photo (1).jpg", "image/jpeg", len(raw))
			Expect(key).To(HaveSuffix("/feedback/" + id + "/My-photo-1-.jpg"))
			store.objects[key] = raw

			resp, out := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			Expect(out["attachment_id"]).To(Equal(id))
			Expect(out["kind"]).To(Equal("image"))
			Expect(out["preview_url"]).NotTo(BeNil())

			Expect(store.objects).NotTo(HaveKey(key))
			var cleaned []byte
			for k, v := range store.objects {
				if strings.Contains(k, "/feedback/"+id+"/saved/") {
					cleaned = v
				}
			}
			Expect(cleaned).NotTo(BeEmpty())
			Expect(bytes.Contains(cleaned, []byte("GPSLatitude"))).To(BeFalse())
			Expect(bytes.Contains(cleaned, []byte("Exif"))).To(BeFalse())

			resp, again := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			Expect(again["attachment_id"]).To(Equal(id))

			sent := send(ann, fiber.Map{"type": "bug", "message": "see photo", "attachment_ids": []string{id}})
			_, detail := do(ann, "GET", "/api/feedback/"+sent["id"].(string), nil)
			atts := detail["attachments"].([]any)
			Expect(atts).To(HaveLen(1))
			Expect(atts[0].(map[string]any)["url"]).To(ContainSubstring("/saved/"))
		})

		savedKeys := func(id string) []string {
			GinkgoHelper()
			var keys []string
			for k := range store.objects {
				if strings.Contains(k, "/feedback/"+id+"/saved/") {
					keys = append(keys, k)
				}
			}
			return keys
		}

		It("saves a PDF where its PUT URL can't replace it", func() {
			id, key := presign(ann, "report.pdf", "application/pdf", 9)
			store.objects[key] = []byte("%PDF-1.7")
			resp, out := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			Expect(out["kind"]).To(Equal("file"))
			Expect(out).NotTo(HaveKey("preview_url"))
			Expect(store.objects).NotTo(HaveKey(key))
			saved := savedKeys(id)
			Expect(saved).To(HaveLen(1))
			Expect(store.objects[saved[0]]).To(Equal([]byte("%PDF-1.7")))

			// A PUT through the still-valid URL after finalize lands beside
			// the saved copy, never on it.
			store.objects[key] = bytes.Repeat([]byte("x"), 64)
			sent := send(ann, fiber.Map{"type": "bug", "message": "see pdf", "attachment_ids": []string{id}})
			_, detail := do(ann, "GET", "/api/feedback/"+sent["id"].(string), nil)
			att := detail["attachments"].([]any)[0].(map[string]any)
			Expect(att["url"]).To(HaveSuffix(saved[0]))
			Expect(att["size"]).To(BeEquivalentTo(8))
			Expect(store.objects[saved[0]]).To(Equal([]byte("%PDF-1.7")))
		})

		It("keeps the upload and its copy for a retry when deleting the upload fails", func() {
			id, key := presign(ann, "report.pdf", "application/pdf", 9)
			store.objects[key] = []byte("%PDF-1.7")
			store.deleteErr = errors.New("storage down")
			resp, out := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			store.deleteErr = nil
			Expect(resp.StatusCode).To(Equal(fiber.StatusServiceUnavailable))
			Expect(out["code"]).To(Equal("processing_unavailable"))
			n, err := repository.CountRows(tenantCtx(), db.NewSelect().Model((*models.PendingUpload)(nil)).Where("pu.id = ?", id))
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(Equal(1), "the pending record is kept so the sweep can delete the upload")
			saved := savedKeys(id)
			Expect(saved).To(HaveLen(1), "the saved copy is kept for the retry")

			// The retry resumes from the recorded copy, even with the upload
			// itself gone, without the file being uploaded again.
			delete(store.objects, key)
			resp, out = do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			Expect(out["size"]).To(BeEquivalentTo(8))
			var a models.FeedbackAttachment
			Expect(db.NewSelect().Model(&a).Where("fba.id = ?", id).Scan(tenantCtx())).To(Succeed())
			Expect(a.S3Key).To(Equal(saved[0]))
		})

		It("keeps the winner's image when two finalizes race", func() {
			raw := jpegWithGPS()
			id, key := presign(ann, "shot.jpg", "image/jpeg", len(raw))
			store.objects[key] = raw
			// The first finalize, about to delete the upload, is overtaken by
			// a second one that saves its own copy and commits first.
			race := &racingStorage{stubStorage: store, key: key}
			userRepo := repository.NewUserRepository(db)
			feedbackRepo := repository.NewFeedbackRepository(db)
			app2 := fiber.New()
			handlers.NewFeedbackHandler(feedback.New(feedbackRepo, userRepo, "1.2.3"), race, false, nil,
				handlers.RequireAuth(repository.NewSessionRepository(db), userRepo, testCookieName)).
				WithAttachments(feedbackRepo, repository.NewPendingUploadRepository(db), images).Register(app2)
			finalize := func() (*http.Response, map[string]any) {
				body, _ := json.Marshal(fiber.Map{"upload_id": id})
				req := httptest.NewRequest("POST", "/api/feedback/attachments/finalize", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.AddCookie(ann)
				resp, err := app2.Test(req, -1)
				Expect(err).NotTo(HaveOccurred())
				var out map[string]any
				_ = json.NewDecoder(resp.Body).Decode(&out)
				return resp, out
			}
			race.overtake = func() {
				resp, out := finalize()
				Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			}

			resp, out := finalize()
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated), "%v", out)
			Expect(out["attachment_id"]).To(Equal(id))
			saved := savedKeys(id)
			Expect(saved).To(HaveLen(1), "the loser deletes only its own copy")
			var a models.FeedbackAttachment
			Expect(db.NewSelect().Model(&a).Where("fba.id = ?", id).Scan(tenantCtx())).To(Succeed())
			Expect(a.S3Key).To(Equal(saved[0]))
		})

		It("refuses types and sizes the form doesn't take", func() {
			resp, out := do(ann, "POST", "/api/feedback/attachments/presign", fiber.Map{"filename": "x.svg", "content_type": "image/svg+xml", "size": 10})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["code"]).To(Equal("unsupported_media_type"))
			resp, out = do(ann, "POST", "/api/feedback/attachments/presign", fiber.Map{"filename": "big.mp4", "content_type": "video/mp4", "size": 11 << 20})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["code"]).To(Equal("too_large"))

			id, key := presign(ann, "big.pdf", "application/pdf", 100)
			store.objects[key] = []byte("%PDF")
			store.headSizeOverride = 11 << 20
			resp, out = do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			store.headSizeOverride = 0
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["code"]).To(Equal("too_large"))
			Expect(store.objects).NotTo(HaveKey(key))
		})

		It("finalizes only the caller's uploads, once uploaded", func() {
			id, key := presign(ann, "a.pdf", "application/pdf", 4)
			resp, out := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["code"]).To(Equal("upload_expired"))

			store.objects[key] = []byte("%PDF")
			resp, _ = do(bob, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			resp, _ = do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))

			resp, out = do(bob, "POST", "/api/feedback", fiber.Map{"type": "bug", "message": "x", "attachment_ids": []string{id}})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["code"]).To(Equal("attachment_invalid"))
		})

		It("asks for a retry while image-service is down, keeping the upload", func() {
			raw := jpegWithGPS()
			id, key := presign(ann, "shot.jpg", "image/jpeg", len(raw))
			store.objects[key] = raw
			images.err = grpcstatus.Error(codes.Unavailable, "image-service down")
			resp, out := do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusServiceUnavailable))
			Expect(out["code"]).To(Equal("processing_unavailable"))
			Expect(store.objects).To(HaveKey(key))

			images.err = nil
			resp, _ = do(ann, "POST", "/api/feedback/attachments/finalize", fiber.Map{"upload_id": id})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		})

		It("limits presigns per user", func() {
			for range 30 {
				presign(ann, "a.pdf", "application/pdf", 4)
			}
			resp, out := do(ann, "POST", "/api/feedback/attachments/presign", fiber.Map{"filename": "a.pdf", "content_type": "application/pdf", "size": 4})
			Expect(resp.StatusCode).To(Equal(fiber.StatusTooManyRequests))
			Expect(out["code"]).To(Equal("rate_limited"))
			Expect(resp.Header.Get("Retry-After")).NotTo(BeEmpty())
		})
	})
	Context("prompts", func() {
		It("offers a due prompt once and takes its answer", func() {
			_, out := do(ann, "GET", "/api/feedback/prompts", nil)
			Expect(out["prompt"]).To(BeNil())

			_, err := db.NewRaw(`UPDATE feedback_settings SET prompts = prompts || '{"day_14": true}'::jsonb`).Exec(context.Background())
			Expect(err).NotTo(HaveOccurred())
			_, err = db.NewRaw(`UPDATE users SET created_at = now() - interval '20 days' WHERE id = ?`, annID).Exec(context.Background())
			Expect(err).NotTo(HaveOccurred())

			_, out = do(ann, "GET", "/api/feedback/prompts", nil)
			Expect(out["prompt"]).To(HaveKeyWithValue("key", "day_14"))
			Expect(out["prompt"]).To(HaveKeyWithValue("answer", "text"))
			resp, _ := do(ann, "POST", "/api/feedback/prompts/day_14/shown", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
			_, out = do(ann, "GET", "/api/feedback/prompts", nil)
			Expect(out["prompt"]).To(BeNil())

			created := send(ann, fiber.Map{"type": "bug", "source": "prompt", "prompt_key": "day_14", "message": "Bulk edit"})
			var f models.Feedback
			Expect(db.NewSelect().Model(&f).Where("fb.id = ?", created["id"]).Scan(tenantCtx())).To(Succeed())
			Expect(f.Type).To(Equal(models.FeedbackTypeIdea))
			Expect(f.Source).To(Equal(models.FeedbackSourcePrompt))

			resp, out = do(ann, "POST", "/api/feedback", fiber.Map{"type": "idea", "source": "prompt", "prompt_key": "day_14", "message": "again"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
			Expect(out["code"]).To(Equal("prompt_not_available"))
		})

		It("refuses unknown keys and a key without source prompt", func() {
			resp, _ := do(ann, "POST", "/api/feedback/prompts/nope/dismiss", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			resp, out := do(ann, "POST", "/api/feedback", fiber.Map{"type": "idea", "prompt_key": "day_14", "message": "x"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["field"]).To(Equal("prompt_key"))
			resp, _ = do(ann, "POST", "/api/feedback/prompts/first_post/dismiss", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
		})
	})

	Context("Assistant ratings", func() {
		BeforeEach(func() {
			for _, m := range []*models.AssistantMessage{
				{ID: "answer", ScopeKind: "workspace", ScopeID: models.DefaultTenantID, Role: "model", Content: "Here is a plan", CreatedBy: annID},
				{ID: "question", ScopeKind: "workspace", ScopeID: models.DefaultTenantID, Role: "user", Content: "Plan my week", CreatedBy: annID},
			} {
				_, err := db.NewInsert().Model(m).Exec(tenantCtx())
				Expect(err).NotTo(HaveOccurred())
			}
		})

		feedbackCount := func() int {
			GinkgoHelper()
			n, err := repository.CountRows(tenantCtx(), db.NewSelect().Model((*models.Feedback)(nil)))
			Expect(err).NotTo(HaveOccurred())
			return n
		}

		It("reports a down vote with reasons, not an up vote", func() {
			resp, out := do(ann, "PUT", "/api/assistant/messages/answer/rating", fiber.Map{"value": "up"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), "%v", out)
			Expect(out["value"]).To(Equal("up"))
			Expect(feedbackCount()).To(Equal(0))

			resp, out = do(ann, "PUT", "/api/assistant/messages/answer/rating", fiber.Map{"value": "down", "reasons": []string{"too_long"}})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), "%v", out)
			Expect(out["feedback_display_id"]).To(MatchRegexp(`^FB-\d+$`))
			var f models.Feedback
			Expect(db.NewSelect().Model(&f).Scan(tenantCtx())).To(Succeed())
			Expect(f.Source).To(Equal(models.FeedbackSourceAssistant))
			Expect(*f.AssistantMessageID).To(Equal("answer"))

			resp, _ = do(ann, "PUT", "/api/assistant/messages/answer/rating", fiber.Map{"value": "down", "comment": "dates wrong"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(feedbackCount()).To(Equal(1))
			Expect(db.NewSelect().Model(&f).Scan(tenantCtx())).To(Succeed())
			Expect(f.Message).To(Equal("dates wrong"))

			resp, _ = do(ann, "DELETE", "/api/assistant/messages/answer/rating", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusNoContent))
			Expect(feedbackCount()).To(Equal(1))
		})

		It("rates only Assistant answers, while thumbs are on", func() {
			resp, _ := do(ann, "PUT", "/api/assistant/messages/question/rating", fiber.Map{"value": "up"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			resp, out := do(ann, "PUT", "/api/assistant/messages/answer/rating", fiber.Map{"value": "down", "reasons": []string{"rude"}})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(out["field"]).To(Equal("reasons"))

			_, err := db.NewRaw(`UPDATE feedback_settings SET assistant_thumbs = false`).Exec(context.Background())
			Expect(err).NotTo(HaveOccurred())
			resp, out = do(ann, "PUT", "/api/assistant/messages/answer/rating", fiber.Map{"value": "up"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
			Expect(out["code"]).To(Equal("feature_off"))
			_, out = do(ann, "GET", "/api/feedback/config", nil)
			Expect(out["assistant_thumbs"]).To(BeFalse())
		})
	})
})
