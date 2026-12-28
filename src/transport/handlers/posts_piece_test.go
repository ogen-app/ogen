package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
)

type pieceResp struct {
	Piece struct {
		ID             string `json:"id"`
		CampaignID     string `json:"campaign_id"`
		OriginalPostID string `json:"original_post_id"`
	} `json:"piece"`
	Posts []models.Post `json:"posts"`
}

var _ = Describe("sets: POST /api/posts/:id/clone with link, GET /api/posts/:id/piece", Ordered, func() {
	var (
		app        *fiber.App
		db         *bun.DB
		authCookie *http.Cookie
		userID     string
		campaignID string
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
		platformRepo := repository.NewPlatformRepository(db)
		campaignTypeRepo := repository.NewCampaignTypeRepository(db)
		campaignRepo := repository.NewCampaignRepository(db, tagRepo, platformRepo, campaignTypeRepo)
		postRepo := repository.NewPostRepository(db)
		versionRepo := repository.NewPostVersionRepository(db)
		attRepo := repository.NewPostAttachmentRepository(db)
		logRepo := repository.NewPostLogRepository(db)
		auth := handlers.RequireAuth(sessionRepo, userRepo, testCookieName)
		pieces := piece.New(db, postRepo, repository.NewPieceRepository(db))

		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		handlers.NewCampaignsHandler(campaignRepo, campaignTypeRepo, auth, nil, nil, nil, handlers.CampaignsOptions{}).Register(app)
		handlers.NewPostsHandler(postRepo, versionRepo, platformRepo, attRepo, auth, handlers.PostsOptions{
			PostLogs: logRepo, Storage: &stubStorage{},
		}).WithPieces(pieces).Register(app)
		handlers.NewPostActionsHandler(postRepo,
			clone.New(db, postRepo, versionRepo, attRepo, platformRepo, logRepo, &stubStorage{}, nil).WithPieces(pieces),
			nil, nil, nil, auth).Register(app)

		userID = seedTenantUser(db, "Setter", "sets@example.com", "sets-password").ID
		authCookie = loginCookie(app, "sets@example.com", "sets-password")

		cBody, _ := json.Marshal(fiber.Map{"name": "Sets Campaign", "campaign_type_id": "Uk"})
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
		for _, t := range []string{"post_attachments", "post_logs","post_versions", "posts", "content_pieces", "campaigns", "sessions", "users", "accounts"} {
			_, err := db.NewDelete().TableExpr(t).Where("1 = 1").Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := db.NewDelete().TableExpr("tenants").Where("id = ?", "t-sets-other").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
	})

	call := func(method, path string, payload any) *http.Response {
		GinkgoHelper()
		var body io.Reader
		if payload != nil {
			raw, _ := json.Marshal(payload)
			body = bytes.NewReader(raw)
		}
		req := httptest.NewRequest(method, path, body)
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(authCookie)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}

	decode := func(resp *http.Response, out any) {
		GinkgoHelper()
		Expect(json.NewDecoder(resp.Body).Decode(out)).To(Succeed())
	}

	createPost := func(title string) models.Post {
		GinkgoHelper()
		resp := call("POST", "/api/posts", fiber.Map{
			"campaign_id": campaignID, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"title": title, "content": "Body of " + title, "cta_type": "none",
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		var p models.Post
		decode(resp, &p)
		return p
	}

	cloneOf := func(id string, body fiber.Map) models.Post {
		GinkgoHelper()
		resp := call("POST", "/api/posts/"+id+"/clone", body)
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		var p models.Post
		decode(resp, &p)
		return p
	}

	rejection := func(resp *http.Response) string {
		GinkgoHelper()
		var out struct {
			Code string `json:"code"`
		}
		decode(resp, &out)
		return out.Code
	}

	It("makes a copy in no set unless link is true", func() {
		orig := createPost("Launch")
		Expect(orig.Piece).To(BeNil())

		plain := cloneOf(orig.ID, nil)
		Expect(plain.Piece).To(BeNil())
		Expect(plain.AdaptedFromVersionID).To(BeNil())
		Expect(plain.Campaign).NotTo(BeNil())

		unlinked := cloneOf(orig.ID, fiber.Map{"target_platform_id": "pQ4yxT3SuE57", "link": false})
		Expect(unlinked.Piece).To(BeNil())
		Expect(unlinked.Title).To(Equal("Launch (Threads)"))

		linked := cloneOf(orig.ID, fiber.Map{"target_platform_id": "pQ4yxT3SuE57", "link": true})
		Expect(linked.Title).To(Equal("Launch"))
		Expect(linked.Piece).NotTo(BeNil())
		Expect(linked.Piece.OriginalPostID).To(Equal(orig.ID))
		Expect(linked.Piece.Size).To(Equal(2))
		Expect(linked.AdaptedFromVersionID).NotTo(BeNil())
		Expect(linked.Campaign).NotTo(BeNil())
		Expect(linked.Platform).NotTo(BeNil())
	})

	It("returns the whole set in member order", func() {
		orig := createPost("Launch")
		later := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)
		sooner := later.Add(-24 * time.Hour)

		a := cloneOf(orig.ID, fiber.Map{"target_platform_id": "pQ4yxT3SuE57", "link": true})
		b := cloneOf(a.ID, fiber.Map{"link": true})
		for id, at := range map[string]time.Time{orig.ID: later, b.ID: sooner} {
			_, err := db.NewUpdate().Model((*models.Post)(nil)).Set("scheduled_at = ?", at).Where("id = ?", id).Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
		attID, err := models.NewID()
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewInsert().Model(&models.PostAttachment{
			ID: attID, PostID: orig.ID, MimeType: "image/png", SizeBytes: 1, Width: 1, Height: 1,
			ChecksumSHA256: "x", S3Key: "k/" + attID, CreatedBy: userID,
		}).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())

		for _, id := range []string{orig.ID, a.ID, b.ID} {
			resp := call("GET", "/api/posts/"+id+"/piece", nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			var out pieceResp
			decode(resp, &out)
			Expect(out.Piece.ID).To(Equal(a.Piece.ID))
			Expect(out.Piece.CampaignID).To(Equal(campaignID))
			Expect(out.Piece.OriginalPostID).To(Equal(orig.ID))
			ids := make([]string, len(out.Posts))
			for i, p := range out.Posts {
				ids[i] = p.ID
				Expect(p.Piece).NotTo(BeNil())
				Expect(p.Piece.IsOriginal).To(Equal(p.ID == orig.ID))
				Expect(p.CoverURL != nil).To(Equal(p.ID == orig.ID), "cover_url of %s", p.ID)
			}
			Expect(ids).To(Equal([]string{b.ID, orig.ID, a.ID}))
		}
	})

	It("answers 404 not_in_piece for a post in no set", func() {
		orig := createPost("Alone")
		resp := call("GET", "/api/posts/"+orig.ID+"/piece", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		Expect(rejection(resp)).To(Equal("not_in_piece"))
	})

	It("answers 404 post_not_found for a missing post or another workspace's", func() {
		resp := call("GET", "/api/posts/nope/piece", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		Expect(rejection(resp)).To(Equal("post_not_found"))

		now := time.Now().UTC()
		_, err := db.NewInsert().Model(&models.Tenant{ID: "t-sets-other", Name: "Other", Slug: "sets-other", TierID: models.DefaultTierID, CreatedAt: now, UpdatedAt: now}).Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
		otherCtx := tenantctx.With(context.Background(), "t-sets-other")
		other := &models.Post{
			ID: "other-post", CampaignID: campaignID, Title: "x", MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
			Status: models.PostStatusDraft, CTAType: models.CTATypeNone, CreatedBy: userID, CreatedAt: now, UpdatedAt: now,
		}
		_, err = db.NewInsert().Model(other).Exec(otherCtx)
		Expect(err).NotTo(HaveOccurred())

		resp = call("GET", "/api/posts/other-post/piece", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusNotFound))
		Expect(rejection(resp)).To(Equal("post_not_found"))
	})
})
