package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/transport/handlers"
)

// A pin's board, cover and AI label ride on posts.platform_options.
var _ = Describe("Post platform options", Ordered, func() {
	const pinterestID = "Pn4vK8mWz1Bc"
	var (
		app        *fiber.App
		db         *bun.DB
		authCookie *http.Cookie
		postRepo   repository.PostRepository
	)

	BeforeAll(func() { db = mustOpenTestDBWithMigrations() })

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
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		campaignRepo := repository.NewCampaignRepository(db, repository.NewTagRepository(db), repository.NewPlatformRepository(db), repository.NewCampaignTypeRepository(db))
		postRepo = repository.NewPostRepository(db)
		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		handlers.NewPostsHandler(postRepo, repository.NewPostVersionRepository(db), repository.NewPlatformRepository(db), repository.NewPostAttachmentRepository(db), auth, handlers.PostsOptions{}).Register(app)

		user := seedTenantUser(db, "Admin", "admin@example.com", "admin-password")
		loginBody, _ := json.Marshal(fiber.Map{"email": "admin@example.com", "password": "admin-password"})
		loginReq := httptest.NewRequest("POST", "/api/sessions", bytes.NewReader(loginBody))
		loginReq.Header.Set("Content-Type", "application/json")
		loginResp, err := app.Test(loginReq)
		Expect(err).NotTo(HaveOccurred())
		authCookie = loginResp.Cookies()[0]

		Expect(campaignRepo.Create(tenantCtx(), &models.Campaign{
			ID: "camp-1", Name: "C", CampaignTypeID: seededCampaignTypeID,
			AssetIDs: models.StringSlice{}, TargetPlatforms: models.CampaignPlatforms{},
			TagIDs: models.StringSlice{}, PublishingDays: models.StringSlice{},
			Status: models.StatusDraft, PublishingTime: "09:00", SpreadMinutes: 15,
			GoalCadence: "month", CreatedBy: user.ID,
		})).To(Succeed())
		now := time.Now().UTC()
		var accounts []models.SocialAccount
		for _, id := range []string{"acc-1", "acc-2"} {
			accounts = append(accounts, models.SocialAccount{ID: id, Platform: "pinterest", ProfileID: "p_test",
				Username: id, DisplayName: id, IsActive: true, RawJSON: "{}", ConnectedAt: now, LastSyncedAt: now})
		}
		Expect(repository.NewSocialAccountRepository(db).ApplyPlan(tenantCtx(), accounts, nil, now)).Error().NotTo(HaveOccurred())
		Expect(postRepo.Create(tenantCtx(), &models.Post{
			ID: "pin-1", CampaignID: "camp-1", PlatformID: pinterestID, PlatformPostType: "image-post",
			Title: "Lemon pasta", Content: "hi", SocialAccountID: "acc-1",
			Status: models.PostStatusDraft, CTAType: models.CTATypeNone,
			MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{}, CreatedBy: user.ID,
		})).To(Succeed())
	})

	AfterEach(func() {
		for _, tbl := range []string{"post_logs", "post_versions", "posts", "campaigns", "sessions", "users", "accounts", "social_accounts"} {
			_, err := db.NewDelete().TableExpr(tbl).Where("1 = 1").Exec(context.Background())
			Expect(err).NotTo(HaveOccurred())
		}
	})

	put := func(body fiber.Map) *http.Response {
		GinkgoHelper()
		base := fiber.Map{"campaign_id": "camp-1", "platform_id": pinterestID, "platform_post_type": "image-post",
			"title": "Lemon pasta", "content": "hi", "social_account_id": "acc-1"}
		maps.Copy(base, body)
		b, _ := json.Marshal(base)
		req := httptest.NewRequest("PUT", "/api/posts/pin-1", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(authCookie)
		resp, err := app.Test(req)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	stored := func() *models.PlatformOptions {
		GinkgoHelper()
		p, err := postRepo.GetByID(tenantCtx(), "pin-1")
		Expect(err).NotTo(HaveOccurred())
		return p.PlatformOptions
	}

	It("stores the board, keeps it when omitted and drops it with a new account", func() {
		resp := put(fiber.Map{"platform_options": fiber.Map{"pinterest": fiber.Map{"board_id": "b1", "board_name": "Recipes", "is_ai_generated": true}}})
		Expect(resp.StatusCode).To(Equal(200))
		var got models.Post
		Expect(json.NewDecoder(resp.Body).Decode(&got)).To(Succeed())
		Expect(got.PlatformOptions.PinterestBoardID()).To(Equal("b1"))

		Expect(put(nil).StatusCode).To(Equal(200))
		Expect(stored().PinterestBoardID()).To(Equal("b1"))

		Expect(put(fiber.Map{"social_account_id": "acc-2"}).StatusCode).To(Equal(200))
		opts := stored()
		Expect(opts.PinterestBoardID()).To(BeEmpty())
		Expect(opts.Pinterest.IsAIGenerated).To(BeTrue())
	})

	It("advises on a pin's image, link and repeats, and on nothing elsewhere", func() {
		at := time.Now().UTC().Add(24 * time.Hour)
		owner, err := postRepo.GetByID(tenantCtx(), "pin-1")
		Expect(err).NotTo(HaveOccurred())
		for _, id := range []string{"pin-2", "pin-3"} {
			Expect(postRepo.Create(tenantCtx(), &models.Post{
				ID: id, CampaignID: "camp-1", PlatformID: pinterestID, PlatformPostType: "image-post",
				Title: "Lemon pasta", Content: "hi", CTAUrl: "https://www.ogen.app/recipes/lemon-pasta/?utm_source=x",
				Status: models.PostStatusScheduled, ScheduledAt: &at, CTAType: models.CTATypeLink,
				MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{}, CreatedBy: owner.CreatedBy,
			})).To(Succeed())
		}
		get := func(id string) []map[string]any {
			GinkgoHelper()
			req := httptest.NewRequest("GET", "/api/posts/"+id+"/advice", nil)
			req.AddCookie(authCookie)
			resp, err := app.Test(req)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(200))
			var body struct {
				Advice []map[string]any `json:"advice"`
			}
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			return body.Advice
		}

		Expect(get("pin-1")).To(ContainElement(HaveKeyWithValue("code", "link_missing")))
		Expect(put(fiber.Map{"cta_url": "https://ogen.app/recipes/lemon-pasta"}).StatusCode).To(Equal(200))
		Expect(get("pin-1")).To(ContainElement(SatisfyAll(
			HaveKeyWithValue("code", "link_repeated"), HaveKeyWithValue("count", BeNumerically("==", 2)))))

		Expect(put(fiber.Map{"platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post"}).StatusCode).To(Equal(200))
		Expect(get("pin-1")).To(BeEmpty())
	})

	It("refuses Pinterest options on another network's post", func() {
		resp := put(fiber.Map{"platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"platform_options": fiber.Map{"pinterest": fiber.Map{"board_id": "b1"}}})
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
	})
})
