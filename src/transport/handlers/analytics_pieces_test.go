package handlers_test

import (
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
	"github.com/ogen-app/ogen/src/infra/database"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/transport/handlers"
)

var _ = Describe("analytics by message: /pieces/:id, /performers?group=message, /messages", Ordered, func() {
	const (
		linkedIn = "AXqWG7U2qnpt"
		threads  = "pQ4yxT3SuE57"
		xTwitter = "81mUCmc2xsKd"
	)
	var (
		h          *postsHarness
		db         *bun.DB
		authCookie *http.Cookie
		userID     string
		campaignID string
		analytics  repository.PostAnalyticsRepository
		published  time.Time
	)

	BeforeAll(func() {
		db = mustOpenTestDBWithMigrations()
		Expect(database.MigrateAnalytics(context.Background(), db)).To(Succeed())
	})

	BeforeEach(func() {
		h = newPostsHarness(db)
		analytics = repository.NewPostAnalyticsRepository(db)
		handlers.NewAnalyticsHandler(analytics, nil, h.posts, h.platforms, repository.NewSocialAccountRepository(db),
			repository.NewCampaignRepository(db, repository.NewTagRepository(db), h.platforms, repository.NewCampaignTypeRepository(db)), nil, nil, h.auth).
			WithPieces(repository.NewPieceRepository(db)).Register(h.app)
		userID = seedTenantUser(db, "Analyst", "analyst@example.com", "analyst-password").ID
		authCookie = loginCookie(h.app, "analyst@example.com", "analyst-password")
		campaignID = h.createCampaign(authCookie, "Messages")
		published = time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	})

	AfterEach(func() {
		ctx := tenantCtx()
		for _, t := range []string{"post_analytics_current", "post_analytics_snapshots", "posts", "content_pieces", "social_accounts", "campaigns", "sessions", "users", "accounts"} {
			_, _ = db.NewDelete().TableExpr(t).Where("1 = 1").Exec(ctx)
		}
		_, _ = db.NewDelete().TableExpr("tenants").Where("id = ?", "t-analytics-other").Exec(context.Background())
	})

	// post seeds a published post, in set piece when not empty, with an
	// analytics row when platformName isn't empty.
	post := func(id, piece, platform, account, platformName string, likes int, metrics models.PostAnalytics) {
		GinkgoHelper()
		p := &models.Post{
			ID: id, CampaignID: campaignID, PlatformID: platform, SocialAccountID: account, Title: "Title " + id, Content: "x",
			MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{}, Status: models.PostStatusPublished,
			Publisher: models.PublisherZernio, PublisherPostID: "z-" + id, CTAType: models.CTATypeNone, CreatedBy: userID,
			PublishedAt: &published,
		}
		if piece != "" {
			p.PieceID = &piece
		}
		Expect(h.posts.Create(tenantCtx(), p)).To(Succeed())
		if platformName == "" {
			return
		}
		metrics.PostID, metrics.PublisherPostID, metrics.Publisher, metrics.Platform = id, "z-"+id, models.PublisherZernio, platformName
		metrics.Likes, metrics.Comments, metrics.Shares, metrics.Clicks = likes, 1, 1, 2
		metrics.PublishedAt, metrics.FirstSeenAt, metrics.LastChangedAt, metrics.LastCheckedAt = &published, published, published, published
		if metrics.Reach > 0 {
			metrics.EngagementRate = float64(likes+2) / float64(metrics.Reach)
		}
		Expect(analytics.Upsert(tenantCtx(), &metrics)).To(Succeed())
	}
	// piece makes post original, already seeded, the original of set id.
	piece := func(id, original string) {
		GinkgoHelper()
		_, err := db.NewInsert().Model(&models.ContentPiece{ID: id, CampaignID: campaignID, OriginalPostID: original}).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewUpdate().Model((*models.Post)(nil)).Set("piece_id = ?", id).Where("id = ?", original).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())
	}
	account := func(id string) {
		GinkgoHelper()
		_, err := db.ExecContext(tenantCtx(), `INSERT INTO social_accounts (id, tenant_id, platform, profile_id, username, display_name, is_active, raw_json, connected_at, last_synced_at)
			VALUES (?, 'default', 'linkedin', 'prof', ?, ?, TRUE, '{}', now(), now())`, id, id, id)
		Expect(err).NotTo(HaveOccurred())
	}
	get := func(path string) (int, map[string]any) {
		GinkgoHelper()
		resp := h.call(authCookie, "GET", path, nil)
		raw, _ := io.ReadAll(resp.Body)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}

	// seedSet is a set over LinkedIn and Threads plus a post in no set on X.
	seedSet := func() {
		GinkgoHelper()
		post("o", "", linkedIn, "", "LinkedIn", 10, models.PostAnalytics{Impressions: 1200, Reach: 800})
		piece("s1", "o")
		post("t", "s1", threads, "", "Threads", 30, models.PostAnalytics{Views: 900, Impressions: 100, Reach: 400})
		post("solo", "", xTwitter, "", "X (Twitter)", 5, models.PostAnalytics{Impressions: 300, Reach: 200})
	}

	It("measures a set across its platforms", func() {
		seedSet()
		status, out := get("/api/analytics/pieces/s1")
		Expect(status).To(Equal(fiber.StatusOK))
		Expect(out["available"]).To(BeTrue())
		data := out["data"].(map[string]any)
		posts := data["posts"].([]any)
		Expect(posts).To(HaveLen(2))
		seen := map[string]string{}
		interactions := map[string]float64{}
		for _, p := range posts {
			row := p.(map[string]any)
			seen[row["post_id"].(string)] = row["seen_by"].(map[string]any)["metric"].(string)
			interactions[row["post_id"].(string)] = row["interactions"].(float64)
			Expect(row["metrics_state"]).To(Equal("ready"))
		}
		Expect(seen).To(Equal(map[string]string{"o": "impressions", "t": "views"}))
		// Link clicks count towards interactions, not engagements.
		Expect(interactions).To(Equal(map[string]float64{"o": 14, "t": 34}))
		totals := data["totals"].(map[string]any)
		Expect(totals["reactions"]).To(BeEquivalentTo(40))
		Expect(totals["engagements"]).To(BeEquivalentTo(44))
		Expect(totals["interactions"]).To(BeEquivalentTo(48))
		Expect(totals).NotTo(HaveKey("reach"))
		Expect(totals).NotTo(HaveKey("impressions"))
		Expect(data["best_post_id"]).To(Equal("t"))
	})

	It("answers 404 for an unknown or another workspace's set, and no_data without a published post", func() {
		status, _ := get("/api/analytics/pieces/nope")
		Expect(status).To(Equal(fiber.StatusNotFound))

		now := time.Now().UTC()
		_, err := db.NewInsert().Model(&models.Tenant{ID: "t-analytics-other", Name: "Other", Slug: "analytics-other", TierID: models.DefaultTierID, CreatedAt: now, UpdatedAt: now}).Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
		other := tenantctx.With(context.Background(), "t-analytics-other")
		Expect(h.posts.Create(other, &models.Post{ID: "their-post", CampaignID: campaignID, Title: "x", MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
			Status: models.PostStatusDraft, CTAType: models.CTATypeNone, CreatedBy: userID})).To(Succeed())
		_, err = db.NewInsert().Model(&models.ContentPiece{ID: "theirs", CampaignID: campaignID, OriginalPostID: "their-post"}).Exec(other)
		Expect(err).NotTo(HaveOccurred())
		status, _ = get("/api/analytics/pieces/theirs")
		Expect(status).To(Equal(fiber.StatusNotFound))

		Expect(h.posts.Create(tenantCtx(), &models.Post{ID: "d", CampaignID: campaignID, Title: "x", MediaURLs: models.StringSlice{}, UsedAssetIDs: models.StringSlice{},
			Status: models.PostStatusDraft, CTAType: models.CTATypeNone, CreatedBy: userID})).To(Succeed())
		piece("unpublished", "d")
		status, out := get("/api/analytics/pieces/unpublished")
		Expect(status).To(Equal(fiber.StatusOK))
		Expect(out["available"]).To(BeFalse())
		Expect(out["reason"]).To(Equal("no_data"))
	})

	It("ranks messages, and leaves group=post as it was", func() {
		seedSet()
		_, plain := get("/api/analytics/performers?window=28d")
		_, post := get("/api/analytics/performers?window=28d&group=post")
		Expect(post).To(Equal(plain))
		Expect(plain["data"].(map[string]any)).NotTo(HaveKey("group"))

		status, out := get("/api/analytics/performers?window=28d&group=message&by=reach")
		Expect(status).To(Equal(fiber.StatusOK))
		data := out["data"].(map[string]any)
		Expect(data["group"]).To(Equal("message"))
		Expect(data["by"]).To(Equal("interactions"))
		Expect(data["total_messages"]).To(BeEquivalentTo(2))
		Expect(data["total_posts"]).To(BeEquivalentTo(3))
		top := data["best"].([]any)[0].(map[string]any)
		Expect(top["piece_id"]).To(Equal("s1"))
		Expect(top["post_id"]).To(Equal("o"))
		Expect(top["campaign_id"]).To(Equal(campaignID))
		Expect(top["engagements"]).To(BeEquivalentTo(44))
		Expect(top["interactions"]).To(BeEquivalentTo(48))

		_, out = get("/api/analytics/performers?window=28d&group=message&platform=threads")
		data = out["data"].(map[string]any)
		Expect(data["total_messages"]).To(BeEquivalentTo(1))
		Expect(data["best"].([]any)[0].(map[string]any)["engagements"]).To(BeEquivalentTo(32))
		Expect(data["best"].([]any)[0].(map[string]any)["interactions"]).To(BeEquivalentTo(34))

		// By message, by is ignored, even when it is no basis at all.
		status, out = get("/api/analytics/performers?window=28d&group=message&by=bogus")
		Expect(status).To(Equal(fiber.StatusOK))
		Expect(out["data"].(map[string]any)["by"]).To(Equal("interactions"))
		status, _ = get("/api/analytics/performers?window=28d&by=bogus")
		Expect(status).To(Equal(fiber.StatusBadRequest))

		status, _ = get("/api/analytics/performers?group=each")
		Expect(status).To(Equal(fiber.StatusBadRequest))
	})

	It("gives a message of one post that post's account and reach, as group=post does", func() {
		account("x-acc")
		account("th-acc")
		on := func(id string) models.PlatformAnalyticsList {
			return models.PlatformAnalyticsList{{Platform: "any", AccountID: id, AccountUsername: id}}
		}
		post("o", "", linkedIn, "", "LinkedIn", 10, models.PostAnalytics{Impressions: 1200, Reach: 800})
		piece("s1", "o")
		post("t", "s1", threads, "th-acc", "Threads", 30, models.PostAnalytics{Views: 900, Reach: 400, PlatformAnalytics: on("th-acc")})
		post("solo", "", xTwitter, "x-acc", "X (Twitter)", 5, models.PostAnalytics{Impressions: 300, Reach: 200, PlatformAnalytics: on("x-acc")})
		// An analytics row that names no account.
		account("li-acc")
		post("bare", "", linkedIn, "li-acc", "LinkedIn", 3, models.PostAnalytics{Impressions: 150, Reach: 100})

		_, out := get("/api/analytics/performers?window=28d&group=post")
		byPost := map[string]map[string]any{}
		for _, r := range out["data"].(map[string]any)["best"].([]any) {
			row := r.(map[string]any)
			byPost[row["post_id"].(string)] = row
		}
		same := func(row map[string]any, postID string) {
			GinkgoHelper()
			Expect(row["account"]).To(Equal(byPost[postID]["account"]))
			Expect(row["reach"]).To(Equal(byPost[postID]["reach"]))
			Expect(row["reach_still_accruing"]).To(Equal(byPost[postID]["reach_still_accruing"]))
		}
		Expect(byPost["solo"]["account"].(map[string]any)["display_name"]).To(Equal("x-acc"))

		_, out = get("/api/analytics/performers?window=28d&group=message")
		rows := map[string]map[string]any{}
		for _, r := range out["data"].(map[string]any)["best"].([]any) {
			row := r.(map[string]any)
			rows[row["post_id"].(string)] = row
		}
		Expect(rows).To(HaveLen(3))
		same(rows["solo"], "solo")
		Expect(rows["solo"]["reach"]).To(BeEquivalentTo(200))
		// The post's own social account labels a row that names none.
		bare := rows["bare"]["account"].(map[string]any)
		Expect(bare["id"]).To(Equal("li-acc"))
		Expect(bare["username"]).To(Equal("li-acc"))
		Expect(bare["display_name"]).To(Equal("li-acc"))
		Expect(rows["bare"]["reach"]).To(BeEquivalentTo(100))
		for _, key := range []string{"account", "reach", "reach_still_accruing"} {
			Expect(rows["o"]).NotTo(HaveKey(key))
		}

		// A set narrowed to one member by the platform filter carries that
		// member's.
		_, out = get("/api/analytics/performers?window=28d&group=message&platform=threads")
		set := out["data"].(map[string]any)["best"].([]any)[0].(map[string]any)
		Expect(set["piece_id"]).To(Equal("s1"))
		same(set, "t")
		Expect(set["account"].(map[string]any)["id"]).To(Equal("th-acc"))
	})

	It("lays out where each message worked", func() {
		seedSet()
		account("li-a")
		account("li-b")
		post("p1", "", linkedIn, "li-a", "LinkedIn", 5, models.PostAnalytics{Impressions: 100, Reach: 100})
		piece("s2", "p1")
		post("p2", "s2", linkedIn, "li-b", "LinkedIn", 50, models.PostAnalytics{Impressions: 100, Reach: 100})

		status, out := get("/api/analytics/messages?window=28d&campaign_id=" + campaignID)
		Expect(status).To(Equal(fiber.StatusOK))
		data := out["data"].(map[string]any)
		Expect(data["platforms"]).To(ConsistOf(linkedIn, threads, xTwitter))
		Expect(data).NotTo(HaveKey("summary"))
		rows := data["rows"].([]any)
		Expect(rows).To(HaveLen(3))
		for _, r := range rows {
			row := r.(map[string]any)
			cells := row["cells"].(map[string]any)
			Expect(cells).To(HaveLen(3))
			switch row["post_id"] {
			case "solo":
				Expect(cells[linkedIn]).To(BeNil())
				Expect(row["piece_id"]).To(BeNil())
			case "p1":
				// Two LinkedIn accounts: one cell, the one with more engagements.
				Expect(cells[linkedIn].(map[string]any)["post_id"]).To(Equal("p2"))
				Expect(cells[threads]).To(BeNil())
			}
		}
		status, _ = get("/api/analytics/messages?window=28d")
		Expect(status).To(Equal(fiber.StatusBadRequest))
		status, _ = get("/api/analytics/messages?window=28d&campaign_id=nope")
		Expect(status).To(Equal(fiber.StatusNotFound))
	})

	It("reports not_configured without the analytics database", func() {
		app := fiber.New()
		handlers.NewAnalyticsHandler(nil, nil, h.posts, h.platforms, nil, nil, nil, nil, h.auth).WithPieces(repository.NewPieceRepository(db)).Register(app)
		for _, path := range []string{"/api/analytics/pieces/s1", "/api/analytics/performers?group=message", "/api/analytics/messages?campaign_id=" + campaignID} {
			req := httptest.NewRequest("GET", path, nil)
			req.AddCookie(authCookie)
			resp, err := app.Test(req, -1)
			Expect(err).NotTo(HaveOccurred())
			var out map[string]any
			Expect(json.NewDecoder(resp.Body).Decode(&out)).To(Succeed())
			Expect(out["reason"]).To(Equal("not_configured"), path)
		}
	})
})
