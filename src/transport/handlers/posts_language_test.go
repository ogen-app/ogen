package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/post_assistant"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/transport/handlers"
)

// stubReviser records the rewrite it was asked for and writes a canned body,
// standing in for the post assistant's writer.
type stubReviser struct {
	db          *bun.DB
	postID      string
	instruction string
	note        string
	err         error
}

func (s *stubReviser) revise(ctx context.Context, postID, instruction, note string) (*post_assistant.Revision, error) {
	s.postID, s.instruction, s.note = postID, instruction, note
	if s.err != nil {
		return nil, s.err
	}
	_, err := s.db.NewUpdate().Table("posts").Set("content = ?", "Hallo Welt").Where("id = ?", postID).Exec(ctx)
	return &post_assistant.Revision{Content: "Hallo Welt"}, err
}

var _ = Describe("PostLanguageHandler", Ordered, func() {
	var (
		app        *fiber.App
		db         *bun.DB
		authCookie *http.Cookie
		campaignID string
		reviser    *stubReviser
	)

	BeforeAll(func() {
		db = mustOpenTestDBWithMigrations()
	})

	BeforeEach(func() {
		app = fiber.New(fiber.Config{
			ErrorHandler: func(c *fiber.Ctx, err error) error {
				code := fiber.StatusInternalServerError
				if e, ok := err.(*fiber.Error); ok {
					code = e.Code
				}
				return c.Status(code).JSON(fiber.Map{"error": err.Error()})
			},
		})
		userRepo := repository.NewUserRepository(db)
		sessionRepo := repository.NewSessionRepository(db)
		tagRepo := repository.NewTagRepository(db)
		campaignTypeRepo := repository.NewCampaignTypeRepository(db)
		campaignRepo := repository.NewCampaignRepository(db, tagRepo, repository.NewPlatformRepository(db), campaignTypeRepo)
		postRepo := repository.NewPostRepository(db)
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		handlers.NewCampaignsHandler(campaignRepo, campaignTypeRepo, auth, nil, nil, nil, handlers.CampaignsOptions{}).Register(app)
		handlers.NewPostsHandler(postRepo, repository.NewPostVersionRepository(db), repository.NewPlatformRepository(db), repository.NewPostAttachmentRepository(db), auth, handlers.PostsOptions{}).Register(app)
		reviser = &stubReviser{db: db}
		handlers.NewPostLanguageHandler(postRepo, repository.NewPostLanguageRepository(db), reviser.revise, nil, auth).Register(app)

		seedTenantUser(db, "Admin", "admin@example.com", "admin-password")
		loginBody, _ := json.Marshal(fiber.Map{"email": "admin@example.com", "password": "admin-password"})
		loginReq := httptest.NewRequest("POST", "/api/sessions", bytes.NewReader(loginBody))
		loginReq.Header.Set("Content-Type", "application/json")
		loginResp, err := app.Test(loginReq, -1)
		Expect(err).NotTo(HaveOccurred())
		Expect(loginResp.StatusCode).To(Equal(fiber.StatusCreated))
		authCookie = loginResp.Cookies()[0]

		cBody, _ := json.Marshal(fiber.Map{"name": "Test Campaign", "campaign_type_id": "Uk"})
		cReq := httptest.NewRequest("POST", "/api/campaigns", bytes.NewReader(cBody))
		cReq.Header.Set("Content-Type", "application/json")
		cReq.AddCookie(authCookie)
		cResp, err := app.Test(cReq, -1)
		Expect(err).NotTo(HaveOccurred())
		Expect(cResp.StatusCode).To(Equal(fiber.StatusCreated))
		var c models.Campaign
		Expect(json.NewDecoder(cResp.Body).Decode(&c)).To(Succeed())
		campaignID = c.ID
	})

	AfterEach(func() {
		for _, table := range []string{"post_logs", "post_versions", "posts", "campaigns", "sessions", "users", "accounts"} {
			_, err := db.NewDelete().TableExpr(table).Where("1 = 1").Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
	})

	createPost := func() models.Post {
		body, _ := json.Marshal(fiber.Map{
			"campaign_id":        campaignID,
			"platform_id":        "AXqWG7U2qnpt",
			"platform_post_type": "text-post",
			"title":              "Hello",
			"content":            "Hello world",
		})
		req := httptest.NewRequest("POST", "/api/posts", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(authCookie)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		var p models.Post
		Expect(json.NewDecoder(resp.Body).Decode(&p)).To(Succeed())
		return p
	}

	setColumn := func(id, column string, value any) {
		_, err := db.NewUpdate().Table("posts").Set("? = ?", bun.Ident(column), value).Where("id = ?", id).Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
	}

	send := func(method, path string, payload fiber.Map) (*http.Response, models.Post) {
		body, _ := json.Marshal(payload)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(authCookie)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		var p models.Post
		if resp.StatusCode == fiber.StatusOK {
			Expect(json.NewDecoder(resp.Body).Decode(&p)).To(Succeed())
		}
		return resp, p
	}

	Describe("PUT /api/posts/:id/language", func() {
		It("keeps the post's language, then clears it", func() {
			post := createPost()
			setColumn(post.ID, "language", "en")

			resp, got := send("PUT", "/api/posts/"+post.ID+"/language", fiber.Map{"keep": true})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(got.LanguageKept).To(Equal("en"))

			resp, got = send("PUT", "/api/posts/"+post.ID+"/language", fiber.Map{"keep": false})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(got.LanguageKept).To(BeEmpty())
		})

		It("is 404 for an unknown post", func() {
			resp, _ := send("PUT", "/api/posts/nope/language", fiber.Map{"keep": true})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		})
	})

	Describe("POST /api/posts/:id/translate", func() {
		It("rewrites the post in the language and records it", func() {
			post := createPost()

			resp, got := send("POST", "/api/posts/"+post.ID+"/translate", fiber.Map{"language": "German"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(reviser.postID).To(Equal(post.ID))
			Expect(reviser.instruction).To(ContainSubstring("German (de)"))
			Expect(reviser.note).To(Equal("Translated to German"))
			Expect(got.Language).To(Equal("de"))
			Expect(got.Content).To(Equal("Hallo Welt"))
		})

		It("is 422 for an unsupported language", func() {
			post := createPost()
			resp, _ := send("POST", "/api/posts/"+post.ID+"/translate", fiber.Map{"language": "Klingon"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			var body map[string]string
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body["code"]).To(Equal("unsupported_language"))
			Expect(reviser.postID).To(BeEmpty())
		})

		It("is 409 for a submitted post", func() {
			post := createPost()
			setColumn(post.ID, "status", string(models.PostStatusPublished))
			resp, _ := send("POST", "/api/posts/"+post.ID+"/translate", fiber.Map{"language": "de"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
			Expect(reviser.postID).To(BeEmpty())
		})

		It("is 404 for an unknown post", func() {
			resp, _ := send("POST", "/api/posts/nope/translate", fiber.Map{"language": "de"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		})

		It("is 402 when the workspace's spend cap is reached", func() {
			post := createPost()
			reviser.err = &usage.LimitExceededError{}
			resp, _ := send("POST", "/api/posts/"+post.ID+"/translate", fiber.Map{"language": "de"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusPaymentRequired))
			var body map[string]string
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body["code"]).To(Equal("usage_limit_exceeded"))
		})

		It("keeps the rewrite when only its version couldn't be saved", func() {
			post := createPost()
			reviser.err = post_assistant.ErrVersionNotSaved
			resp, got := send("POST", "/api/posts/"+post.ID+"/translate", fiber.Map{"language": "fr"})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			Expect(got.Language).To(Equal("fr"))
		})
	})
})
