package handlers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

type pieceResp struct {
	Piece struct {
		ID             string `json:"id"`
		CampaignID     string `json:"campaign_id"`
		OriginalPostID string `json:"original_post_id"`
	} `json:"piece"`
	Posts []models.Post `json:"posts"`
}

// tooLongThread is what the fake writer writes for a thread: more posts on X
// than a thread holds.
var tooLongThread = strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 50)+"\n\n", 30))

var _ = Describe("sets: clone with link, read, link, unlink, original, suggestions, shift, filter", Ordered, func() {
	var (
		h          *postsHarness
		db         *bun.DB
		authCookie *http.Cookie
		userID     string
		campaignID string
	)

	BeforeAll(func() {
		db = mustOpenTestDBWithMigrations()
	})

	BeforeEach(func() {
		h = newPostsHarness(db)
		dates := &update.Service{Posts: h.posts, Logs: h.logs}
		pieces := piece.New(db, h.posts, repository.NewPieceRepository(db)).
			WithEvents(h.logs, nil).
			WithMoveDate(dates.MoveDate)
		driftSvc := drift.New(db, h.platforms).
			WithCarrier(func(context.Context, string, []textdiff.Change) (string, error) { return "Carried over", nil })
		handlers.NewPostsHandler(h.posts, h.versions, h.platforms, h.atts, h.auth, handlers.PostsOptions{
			PostLogs: h.logs, Storage: &stubStorage{}, DB: db,
		}).WithPieces(pieces).WithDrift(driftSvc).Register(h.app)
		cloneSvc := clone.New(db, h.posts, h.versions, h.atts, h.platforms, h.logs, &stubStorage{}, nil).WithPieces(pieces)
		adaptSvc := adapt.New(db, h.posts, h.platforms, pieces, cloneSvc, nil,
			func(_ context.Context, _, platformID, postType string) (string, string, error) {
				if postType == models.PostTypeThread {
					return tooLongThread, postType, nil
				}
				return "Written for " + platformID, postType, nil
			}, nil)
		handlers.NewPostActionsHandler(h.posts, cloneSvc, nil, nil, nil, h.auth).WithAdapt(adaptSvc).Register(h.app)

		userID = seedTenantUser(db, "Setter", "sets@example.com", "sets-password").ID
		authCookie = loginCookie(h.app, "sets@example.com", "sets-password")
		campaignID = h.createCampaign(authCookie, "Sets Campaign")
	})

	AfterEach(func() {
		for _, t := range []string{"post_attachments", "post_logs", "post_versions", "posts", "content_pieces", "campaigns", "sessions", "users", "accounts"} {
			_, err := db.NewDelete().TableExpr(t).Where("1 = 1").Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
		_, err := db.NewDelete().TableExpr("tenants").Where("id = ?", "t-sets-other").Exec(context.Background())
		Expect(err).NotTo(HaveOccurred())
	})

	call := func(method, path string, payload any) *http.Response {
		GinkgoHelper()
		return h.call(authCookie, method, path, payload)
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

	// rejected checks a coded rejection and returns its body.
	rejected := func(resp *http.Response, status int, code string) map[string]any {
		GinkgoHelper()
		Expect(resp.StatusCode).To(Equal(status))
		var out map[string]any
		decode(resp, &out)
		Expect(out["code"]).To(Equal(code))
		return out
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

	It("links, unlinks and changes the original", func() {
		a, b, c := createPost("A"), createPost("B"), createPost("C")

		resp := call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID, c.ID, b.ID}})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var summary models.PieceSummary
		decode(resp, &summary)
		Expect(summary.OriginalPostID).To(Equal(a.ID))
		Expect(summary.IsOriginal).To(BeTrue())
		Expect(summary.Size).To(Equal(3))

		resp = call("POST", "/api/posts/"+c.ID+"/piece/original", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		decode(resp, &summary)
		Expect(summary.OriginalPostID).To(Equal(c.ID))
		Expect(summary.IsOriginal).To(BeTrue())

		resp = call("POST", "/api/posts/"+b.ID+"/piece/detach", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		resp = call("POST", "/api/posts/"+b.ID+"/piece/detach", nil)
		rejected(resp, fiber.StatusNotFound, "not_in_piece")
		rejected(call("POST", "/api/posts/"+b.ID+"/piece/original", nil), fiber.StatusNotFound, "not_in_piece")
		rejected(call("POST", "/api/posts/nope/piece/detach", nil), fiber.StatusNotFound, "post_not_found")
	})

	It("answers a link's rejections with their codes", func() {
		a, b := createPost("A"), createPost("B")
		x, y := createPost("X"), createPost("Y")
		Expect(call("POST", "/api/posts/"+x.ID+"/piece/link", fiber.Map{"post_ids": []string{y.ID}}).StatusCode).To(Equal(fiber.StatusOK))
		elsewhere := h.createCampaign(authCookie, "Elsewhere")
		resp := call("POST", "/api/posts", fiber.Map{
			"campaign_id": elsewhere, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"title": "Z", "content": "Body", "cta_type": "none",
		})
		var z models.Post
		decode(resp, &z)

		rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{}}), fiber.StatusBadRequest, "invalid_post_ids")
		many := make([]string, 21)
		for i := range many {
			many[i] = fmt.Sprintf("p%d", i)
		}
		rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": many}), fiber.StatusBadRequest, "invalid_post_ids")
		out := rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID, "gone"}}), fiber.StatusNotFound, "post_not_found")
		Expect(out["post_id"]).To(Equal("gone"))
		out = rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{a.ID}}), fiber.StatusUnprocessableEntity, "same_post")
		Expect(out["post_id"]).To(Equal(a.ID))
		out = rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID, z.ID}}), fiber.StatusUnprocessableEntity, "different_campaign")
		Expect(out["post_id"]).To(Equal(z.ID))
		out = rejected(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{y.ID}}), fiber.StatusConflict, "in_another_piece")
		Expect(out["post_id"]).To(Equal(y.ID))
		Expect(out["piece_id"]).NotTo(BeEmpty())
		// Nothing was linked by the refused calls.
		resp = call("GET", "/api/posts/"+b.ID, nil)
		var got models.Post
		decode(resp, &got)
		Expect(got.Piece).To(BeNil())
	})

	It("suggests posts that carry the same message", func() {
		a := createPost("Spring pricing update")
		b := createPost("Spring pricing update")
		createPost("Something else")
		resp := call("GET", "/api/posts/"+a.ID+"/piece/suggestions", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var out struct {
			Items []struct {
				Post         models.Post `json:"post"`
				Reasons      []string    `json:"reasons"`
				InOtherPiece bool        `json:"in_other_piece"`
			} `json:"items"`
		}
		decode(resp, &out)
		Expect(out.Items).To(HaveLen(1))
		Expect(out.Items[0].Post.ID).To(Equal(b.ID))
		Expect(out.Items[0].Post.Campaign).NotTo(BeNil())
		Expect(out.Items[0].Reasons).To(Equal([]string{"same_title", "similar_opening"}))
		rejected(call("GET", "/api/posts/nope/piece/suggestions", nil), fiber.StatusNotFound, "post_not_found")
	})

	It("moves a set by days", func() {
		a, b, c := createPost("A"), createPost("B"), createPost("C")
		for id, day := range map[string]int{a.ID: 10, b.ID: 11} {
			_, err := db.NewUpdate().Model((*models.Post)(nil)).Set("scheduled_at = ?", time.Date(2027, 1, day, 9, 0, 0, 0, time.UTC)).Where("id = ?", id).Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID, c.ID}}).StatusCode).To(Equal(fiber.StatusOK))
		resp := call("GET", "/api/posts/"+a.ID, nil)
		var got models.Post
		decode(resp, &got)
		pieceID := got.Piece.ID

		resp = call("POST", "/api/pieces/"+pieceID+"/shift", fiber.Map{"days": 3, "except_post_id": b.ID, "tz": "UTC"})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var res struct {
			Moved   []string `json:"moved"`
			Skipped []struct {
				PostID string `json:"post_id"`
				Reason string `json:"reason"`
			} `json:"skipped"`
		}
		decode(resp, &res)
		Expect(res.Moved).To(Equal([]string{a.ID}))
		Expect(res.Skipped).To(HaveLen(1))
		Expect(res.Skipped[0].PostID).To(Equal(c.ID))
		Expect(res.Skipped[0].Reason).To(Equal("unscheduled"))

		rejected(call("POST", "/api/pieces/"+pieceID+"/shift", fiber.Map{"days": 0}), fiber.StatusBadRequest, "invalid_days")
		rejected(call("POST", "/api/pieces/"+pieceID+"/shift", fiber.Map{"days": 400}), fiber.StatusBadRequest, "invalid_days")
		rejected(call("POST", "/api/pieces/"+pieceID+"/shift", fiber.Map{"days": 1, "tz": "Mars/Base"}), fiber.StatusBadRequest, "invalid_filter")
		rejected(call("POST", "/api/pieces/"+pieceID+"/shift", fiber.Map{"days": 1, "except_post_id": createPost("D").ID}), fiber.StatusUnprocessableEntity, "not_a_member")
		rejected(call("POST", "/api/pieces/nope/shift", fiber.Map{"days": 1}), fiber.StatusNotFound, "piece_not_found")
	})

	It("filters both posts lists by their part in a set", func() {
		a, b, c := createPost("A"), createPost("B"), createPost("C")
		Expect(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID}}).StatusCode).To(Equal(fiber.StatusOK))
		ids := func(path string) []string {
			GinkgoHelper()
			resp := call("GET", path, nil)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			var posts []models.Post
			decode(resp, &posts)
			out := make([]string, len(posts))
			for i, p := range posts {
				out[i] = p.ID
			}
			return out
		}
		for _, base := range []string{"/api/posts?", "/api/campaigns/" + campaignID + "/posts?"} {
			Expect(ids(base + "adaptations=originals")).To(Equal([]string{a.ID}))
			Expect(ids(base + "adaptations=adaptations")).To(Equal([]string{b.ID}))
			Expect(ids(base + "adaptations=in_set")).To(Equal([]string{a.ID, b.ID}))
			Expect(ids(base + "adaptations=none")).To(Equal([]string{c.ID}))
			Expect(ids(base + "adaptations=any")).To(Equal([]string{a.ID, b.ID, c.ID}))
			rejected(call("GET", base+"adaptations=copies", nil), fiber.StatusBadRequest, "invalid_filter")
		}
	})

	It("takes a post out of its set when a PUT moves it to another campaign", func() {
		a, b, c := createPost("A"), createPost("B"), createPost("C")
		Expect(call("POST", "/api/posts/"+a.ID+"/piece/link", fiber.Map{"post_ids": []string{b.ID, c.ID}}).StatusCode).To(Equal(fiber.StatusOK))
		elsewhere := h.createCampaign(authCookie, "Elsewhere")
		resp := call("PUT", "/api/posts/"+a.ID, fiber.Map{
			"campaign_id": elsewhere, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"title": "A", "content": "Body of A", "cta_type": "none", "status": "draft",
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var moved models.Post
		decode(resp, &moved)
		Expect(moved.CampaignID).To(Equal(elsewhere))
		Expect(moved.Piece).To(BeNil())
		resp = call("GET", "/api/posts/"+b.ID, nil)
		var left models.Post
		decode(resp, &left)
		Expect(left.Piece).NotTo(BeNil())
		Expect(left.Piece.OriginalPostID).To(Equal(b.ID))
		Expect(left.Piece.Size).To(Equal(2))
	})

	It("shows, carries over and keeps an adaptation's drift", func() {
		orig, a := createPost("Original"), createPost("Adaptation")
		Expect(call("POST", "/api/posts/"+orig.ID+"/piece/link", fiber.Map{"post_ids": []string{a.ID}}).StatusCode).To(Equal(fiber.StatusOK))
		get := func(id string) models.Post {
			GinkgoHelper()
			var p models.Post
			decode(call("GET", "/api/posts/"+id, nil), &p)
			return p
		}
		Expect(get(a.ID).BehindOriginal).To(BeFalse())
		rejected(call("GET", "/api/posts/"+a.ID+"/original-diff", nil), fiber.StatusConflict, "not_behind")

		// The editor's autosave of the original's body.
		resp := call("PUT", "/api/posts/"+orig.ID, fiber.Map{
			"campaign_id": campaignID, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"title": "Original", "content": "A new body", "cta_type": "none", "status": "draft",
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		behind := get(a.ID)
		Expect(behind.BehindOriginal).To(BeTrue())
		Expect(behind.OriginalChangedAt).NotTo(BeNil())
		Expect(get(orig.ID).BehindOriginal).To(BeFalse())
		// Every read of the set says which member is behind.
		members := get(orig.ID).Piece.Members
		Expect(members).To(ContainElement(SatisfyAll(
			HaveField("PostID", a.ID), HaveField("BehindOriginal", true), HaveField("OriginalChangedAt", Not(BeNil())))))
		Expect(members).To(ContainElement(SatisfyAll(HaveField("PostID", orig.ID), HaveField("BehindOriginal", false))))

		resp = call("GET", "/api/posts/"+a.ID+"/original-diff", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var diff struct {
			FromVersionID string  `json:"from_version_id"`
			ToVersionID   *string `json:"to_version_id"`
			ChangedBy     *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"changed_by"`
			Diff []struct {
				Before    []string `json:"before"`
				After     []string `json:"after"`
				Paragraph *int     `json:"paragraph"`
			} `json:"diff"`
		}
		decode(resp, &diff)
		Expect(diff.FromVersionID).NotTo(BeEmpty())
		Expect(diff.ToVersionID).To(BeNil())
		Expect(diff.ChangedBy).NotTo(BeNil())
		Expect(diff.ChangedBy.ID).To(Equal(userID))
		Expect(diff.ChangedBy.Name).To(Equal("Setter"))
		Expect(diff.Diff).To(HaveLen(1))
		Expect(diff.Diff[0].After).To(Equal([]string{"A new body"}))
		Expect(diff.Diff[0].Paragraph).To(HaveValue(Equal(1)))

		resp = call("POST", "/api/posts/"+a.ID+"/carry-over", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var proposal struct {
			Content     string `json:"content"`
			ToVersionID string `json:"to_version_id"`
		}
		decode(resp, &proposal)
		Expect(proposal.Content).To(Equal("Carried over"))
		Expect(get(a.ID).Content).To(Equal("Body of Adaptation"))

		put := func(versionID string) *http.Response {
			GinkgoHelper()
			return call("PUT", "/api/posts/"+a.ID, fiber.Map{
				"campaign_id": campaignID, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
				"title": "Adaptation", "content": proposal.Content, "cta_type": "none", "status": "draft",
				"caught_up_to_version_id": versionID,
			})
		}
		rejected(put("not-a-version"), fiber.StatusUnprocessableEntity, "version_not_of_original")
		Expect(put(proposal.ToVersionID).StatusCode).To(Equal(fiber.StatusOK))
		saved := get(a.ID)
		Expect(saved.BehindOriginal).To(BeFalse())
		Expect(saved.Content).To(Equal("Carried over"))

		// Keep: in step without a change of text.
		Expect(call("PUT", "/api/posts/"+orig.ID, fiber.Map{
			"campaign_id": campaignID, "platform_id": "AXqWG7U2qnpt", "platform_post_type": "text-post",
			"title": "Original", "content": "Yet another body", "cta_type": "none", "status": "draft",
		}).StatusCode).To(Equal(fiber.StatusOK))
		Expect(get(a.ID).BehindOriginal).To(BeTrue())
		resp = call("POST", "/api/posts/"+a.ID+"/keep", nil)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var kept models.Post
		decode(resp, &kept)
		Expect(kept.BehindOriginal).To(BeFalse())
		Expect(kept.Content).To(Equal("Carried over"))
		// A second keep, as from another tab, finds it in step.
		rejected(call("POST", "/api/posts/"+a.ID+"/keep", nil), fiber.StatusConflict, "not_behind")
		rejected(call("POST", "/api/posts/"+orig.ID+"/keep", nil), fiber.StatusConflict, "is_original")
		rejected(call("POST", "/api/posts/"+a.ID+"/carry-over", nil), fiber.StatusConflict, "not_behind")
		rejected(call("POST", "/api/posts/nope/keep", nil), fiber.StatusNotFound, "post_not_found")
	})

	It("adapts a post to several platforms", func() {
		orig := createPost("Launch")
		resp := call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{
			"targets": []fiber.Map{{"platform_id": "pQ4yxT3SuE57"}, {"platform_id": "81mUCmc2xsKd"}},
			"mode":    "copy", "schedule": "unscheduled", "dry_run": true,
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var dry struct {
			Drafts []struct {
				Target  map[string]string `json:"target"`
				Content string            `json:"content"`
			} `json:"drafts"`
			Failed []any `json:"failed"`
		}
		decode(resp, &dry)
		Expect(dry.Drafts).To(HaveLen(2))
		Expect(dry.Drafts[0].Target["post_type"]).To(Equal("text-post"))
		Expect(dry.Failed).To(BeEmpty())

		resp = call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{
			"targets": []fiber.Map{{"platform_id": "pQ4yxT3SuE57"}, {"platform_id": "AXqWG7U2qnpt"}},
			"mode":    "rewrite", "schedule": "unscheduled",
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var created struct {
			Posts  []models.Post `json:"posts"`
			Failed []struct {
				Target map[string]string `json:"target"`
				Code   string            `json:"code"`
			} `json:"failed"`
		}
		decode(resp, &created)
		Expect(created.Posts).To(HaveLen(1))
		Expect(created.Posts[0].Content).To(Equal("Written for pQ4yxT3SuE57"))
		Expect(created.Posts[0].Piece).NotTo(BeNil())
		Expect(created.Posts[0].Piece.OriginalPostID).To(Equal(orig.ID))
		Expect(created.Failed).To(HaveLen(1))
		Expect(created.Failed[0].Code).To(Equal("account_already_in_piece"))

		rejected(call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{"targets": []fiber.Map{}, "mode": "copy", "schedule": "unscheduled"}),
			fiber.StatusConflict, "no_targets")
		out := rejected(call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{"targets": []fiber.Map{{"platform_id": "nope"}}, "mode": "copy", "schedule": "unscheduled"}),
			fiber.StatusUnprocessableEntity, "invalid_platform")
		Expect(out["target"]).To(HaveKeyWithValue("platform_id", "nope"))
		rejected(call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{"targets": []fiber.Map{{"platform_id": "pQ4yxT3SuE57"}}, "mode": "copy", "schedule": "unscheduled"}),
			fiber.StatusUnprocessableEntity, "account_already_in_piece")
		rejected(call("POST", "/api/posts/nope/adapt", fiber.Map{"targets": []fiber.Map{{"platform_id": "pQ4yxT3SuE57"}}, "mode": "copy", "schedule": "unscheduled"}),
			fiber.StatusNotFound, "post_not_found")
	})

	It("says how long a thread too long to adapt would be", func() {
		orig := createPost("Launch")
		// The original's own account fails as account_already_in_piece, which
		// carries no counts.
		targets := []fiber.Map{{"platform_id": splitXPlatform, "post_type": "thread"}, {"platform_id": "pQ4yxT3SuE57"}, {"platform_id": "AXqWG7U2qnpt"}}
		for _, dryRun := range []bool{true, false} {
			resp := call("POST", "/api/posts/"+orig.ID+"/adapt", fiber.Map{
				"targets": targets, "mode": "rewrite", "schedule": "unscheduled", "dry_run": dryRun,
			})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			var out struct {
				Failed []map[string]any `json:"failed"`
			}
			decode(resp, &out)
			Expect(out.Failed).To(HaveLen(2), "dry_run %v", dryRun)
			Expect(out.Failed[0]).To(SatisfyAll(
				HaveKeyWithValue("code", "thread_too_long"),
				HaveKeyWithValue("target", HaveKeyWithValue("platform_id", splitXPlatform)),
				HaveKeyWithValue("posts", BeNumerically(">", 25)),
				HaveKeyWithValue("max_posts", BeNumerically("==", 25)),
			), "dry_run %v", dryRun)
			Expect(out.Failed[1]).To(SatisfyAll(
				HaveKeyWithValue("code", "account_already_in_piece"),
				Not(HaveKey("posts")), Not(HaveKey("max_posts")),
			), "dry_run %v", dryRun)
		}
	})
})
