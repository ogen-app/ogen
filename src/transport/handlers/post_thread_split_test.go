package handlers_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/restore"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
)

const (
	splitThreadsPlatform  = "pQ4yxT3SuE57" // Threads: 500 characters a post
	splitXPlatform        = "81mUCmc2xsKd" // X: 280 characters a post
	splitFacebookPlatform = "zBU1zqVICGfk" // no thread post type
)

type splitResp struct {
	Post                  models.Post `json:"post"`
	Posts                 int         `json:"posts"`
	PreviousVersionNumber int         `json:"previous_version_number"`
	VersionNumber         int         `json:"version_number"`
	MediaOnFirstPost      int         `json:"media_on_first_post"`
}

// splitWords is a body's words without its divider lines, so a split can be
// checked to keep every word.
func splitWords(body string) []string {
	var words []string
	for line := range strings.Lines(body) {
		if t := strings.TrimSpace(line); t != "***" {
			words = append(words, strings.Fields(t)...)
		}
	}
	return words
}

var _ = Describe("POST /api/posts/:id/thread/split", Ordered, func() {
	var (
		app        *fiber.App
		db         *bun.DB
		authCookie *http.Cookie
		userID     string
		campaignID string
		hub        eventhub.Hub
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

		handlers.NewSessionsHandler(userRepo, repository.NewAccountRepository(db), sessionRepo, testCookieName, false, nil).Register(app)
		handlers.NewCampaignsHandler(campaignRepo, campaignTypeRepo, auth, nil, nil, nil, handlers.CampaignsOptions{}).Register(app)
		handlers.NewPostsHandler(postRepo, versionRepo, platformRepo, attRepo, auth, handlers.PostsOptions{PostLogs: logRepo}).Register(app)
		hub = eventhub.New(eventhub.Config{})
		restoreSvc := restore.New(db, postRepo, versionRepo, logRepo, nil)
		restoreSvc.SetPlatforms(platformRepo)
		handlers.NewPostActionsHandler(postRepo,
			clone.New(db, postRepo, versionRepo, attRepo, platformRepo, logRepo, &stubStorage{}, nil),
			restoreSvc,
			threadsplit.New(db, postRepo, platformRepo, attRepo, logRepo, hub),
			nil, auth).WithAvatarLinks(&stubStorage{}, false).Register(app)

		userID = seedTenantUser(db, "Splitter", "split@example.com", "split-password").ID
		authCookie = loginCookie(app, "split@example.com", "split-password")

		cBody, _ := json.Marshal(fiber.Map{"name": "Split Campaign", "campaign_type_id": "Uk"})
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
		for _, t := range []string{"post_attachments", "post_logs", "post_versions", "posts", "social_accounts", "campaigns", "sessions", "users", "accounts"} {
			_, err := db.NewDelete().TableExpr(t).Where("1 = 1").Exec(tenantCtx())
			Expect(err).NotTo(HaveOccurred())
		}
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

	createPost := func(platformID, postType, content string) models.Post {
		GinkgoHelper()
		resp := call("POST", "/api/posts", fiber.Map{
			"campaign_id": campaignID, "platform_id": platformID, "platform_post_type": postType,
			"title": "Long post", "content": content, "cta_type": "none",
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
		var p models.Post
		Expect(json.NewDecoder(resp.Body).Decode(&p)).To(Succeed())
		return p
	}

	split := func(id string) (*http.Response, splitResp) {
		GinkgoHelper()
		resp := call("POST", "/api/posts/"+id+"/thread/split", nil)
		var out splitResp
		if resp.StatusCode == fiber.StatusOK {
			Expect(json.NewDecoder(resp.Body).Decode(&out)).To(Succeed())
		}
		return resp, out
	}

	// seedAttachment adds an image to the post, pinned to thread post idx
	// (nil: no post).
	seedAttachment := func(postID string, position int, idx *int) {
		GinkgoHelper()
		id, err := models.NewID()
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewInsert().Model(&models.PostAttachment{
			ID: id, PostID: postID, Position: position, SegmentIndex: idx, MimeType: "image/png",
			SizeBytes: 1, Width: 1, Height: 1, ChecksumSHA256: "x", S3Key: "k/" + id, CreatedBy: userID,
		}).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())
	}

	segmentIndexes := func(postID string) []*int {
		GinkgoHelper()
		atts, err := repository.NewPostAttachmentRepository(db).ListByPostID(tenantCtx(), postID)
		Expect(err).NotTo(HaveOccurred())
		out := make([]*int, len(atts))
		for i, a := range atts {
			out[i] = a.SegmentIndex
		}
		return out
	}

	// putPost saves the post with a new type, as the editor does.
	putPost := func(p models.Post, postType string) {
		GinkgoHelper()
		resp := call("PUT", "/api/posts/"+p.ID, fiber.Map{
			"campaign_id": campaignID, "platform_id": p.PlatformID, "platform_post_type": postType,
			"title": p.Title, "content": p.Content, "cta_type": "none", "status": models.PostStatusDraft,
		})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
	}

	errorCode := func(resp *http.Response) map[string]any {
		GinkgoHelper()
		var body map[string]any
		Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
		return body
	}

	// A 906-character body: three paragraphs of short sentences, each too
	// long to share a Threads post with the next.
	para := strings.TrimSpace(strings.Repeat("Every sentence in this post is short. ", 8))
	last := para[:len(para)-len(" short.")]
	longBody := para + "\n\n" + para + "\n\n" + last

	It("splits a long Threads post into a thread, keeping every word", func() {
		Expect([]rune(longBody)).To(HaveLen(906))
		p := createPost(splitThreadsPlatform, "text-post", longBody)

		resp, out := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(out.Post.PlatformPostType).To(Equal(models.PostTypeThread))
		Expect(out.Posts).To(Equal(3))
		Expect(out.Post.ThreadSegments).To(HaveLen(3))
		for _, s := range out.Post.ThreadSegments {
			Expect(platforms.VisibleLen(s.Content)).To(BeNumerically("<=", 500))
		}
		Expect(out.Post.Content).To(Equal(para + "\n\n***\n\n" + para + "\n\n***\n\n" + last))
		Expect(splitWords(out.Post.Content)).To(Equal(strings.Fields(longBody)))
		Expect(out.VersionNumber).To(Equal(out.PreviousVersionNumber + 1))
	})

	It("tells the post's subscribers it was split, with the versions to undo it by", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		events, unsubscribe, err := hub.Subscribe(tenantCtx(), eventhub.SubscribeOpts{
			UserID: userID, Topics: []string{"entity:post:" + p.ID},
		})
		Expect(err).NotTo(HaveOccurred())
		defer unsubscribe()

		_, out := split(p.ID)
		var ev eventhub.Event
		Eventually(events).Should(Receive(&ev))
		Expect(ev.Type).To(Equal("post.thread_split"))
		Expect(ev.Payload).To(Equal(map[string]any{
			"posts":                 3,
			"previousVersionNumber": out.PreviousVersionNumber,
			"versionNumber":         out.VersionNumber,
		}))
	})

	It("is undone by restoring previous_version_number", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		_, out := split(p.ID)

		resp := call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": out.PreviousVersionNumber})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var restored struct {
			Post models.Post `json:"post"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.Post.Content).To(Equal(longBody))
		Expect(restored.Post.PlatformPostType).To(Equal("text-post"))
		Expect(restored.Post.ThreadSegments).To(BeEmpty())

		// Restoring the split's own version makes it a thread again.
		resp = call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": out.VersionNumber})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.Post.PlatformPostType).To(Equal(models.PostTypeThread))
		Expect(restored.Post.ThreadSegments).To(HaveLen(3))
	})

	It("returns the post's account with a link to its stored picture", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		now := time.Now().UTC()
		_, err := db.NewInsert().Model(&models.SocialAccount{
			ID: "acc-split", Platform: "threads", ProfileID: "p-split", Username: "acme",
			SourceAvatarURL: "https://cdn.example.com/expired.jpg", AvatarKey: "t/x/acc-split/avatar",
			IsActive: true, RawJSON: "{}", ConnectedAt: now, LastSyncedAt: now,
		}).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewUpdate().Model((*models.Post)(nil)).Set("social_account_id = ?", "acc-split").
			Where("id = ?", p.ID).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())
		const picture = "https://pub.example.com/signed/t/x/acc-split/avatar"

		_, out := split(p.ID)
		Expect(out.Post.SocialAccount).NotTo(BeNil())
		Expect(out.Post.SocialAccount.AvatarURL).To(Equal(picture))

		resp := call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": out.PreviousVersionNumber})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var restored struct {
			Post models.Post `json:"post"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.Post.SocialAccount).NotTo(BeNil())
		Expect(restored.Post.SocialAccount.AvatarURL).To(Equal(picture))
	})

	It("puts every attachment on the first post", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		seedAttachment(p.ID, 0, nil)
		seedAttachment(p.ID, 1, new(2))

		resp, out := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(out.MediaOnFirstPost).To(Equal(2))
		Expect(segmentIndexes(p.ID)).To(Equal([]*int{nil, nil}))
	})

	It("keeps a post type changed by a plain edit when a restore changes it", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		_, out := split(p.ID)
		// Back to a text post by an edit, which saves no version.
		p.Content = out.Post.Content
		putPost(p, "text-post")

		// Restoring the thread version, whose body is the live one, saves
		// the text post first.
		resp := call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": out.VersionNumber})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var restored struct {
			Post                models.Post `json:"post"`
			NewVersionNumber    int         `json:"new_version_number"`
			AutoSnapshotCreated bool        `json:"auto_snapshot_created"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.AutoSnapshotCreated).To(BeTrue())
		Expect(restored.Post.PlatformPostType).To(Equal(models.PostTypeThread))

		resp = call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": restored.NewVersionNumber - 1})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.Post.PlatformPostType).To(Equal("text-post"))
	})

	It("keeps the author's dividers and splits only a post still too long", func() {
		long := strings.TrimSpace(strings.Repeat("This part runs long. ", 20))
		p := createPost(splitXPlatform, "text-post", "Opening post.\n\n***\n\n"+long)

		resp, out := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(out.Post.Content).To(HavePrefix("Opening post.\n\n***\n\n"))
		Expect(out.Posts).To(Equal(3))
	})

	It("saves a thread written in place of the post's words, with its note, and one restore undoes it", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		written := "The hook.\n\n***\n\nThe first idea.\n\n***\n\nThe second idea."
		svc := threadsplit.New(db, repository.NewPostRepository(db), repository.NewPlatformRepository(db),
			repository.NewPostAttachmentRepository(db), repository.NewPostLogRepository(db), nil)

		res, err := svc.Split(tenantCtx(), p.ID, threadsplit.Options{
			Actor: userID, Trigger: threadsplit.TriggerAssistant, Body: written, Note: "Rewritten as a thread",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Post.Content).To(Equal(written))
		Expect(res.Post.PlatformPostType).To(Equal(models.PostTypeThread))
		Expect(res.Post.ThreadSegments).To(HaveLen(3))

		versions, err := repository.NewPostVersionRepository(db).ListByPostID(tenantCtx(), p.ID)
		Expect(err).NotTo(HaveOccurred())
		last := versions[len(versions)-1]
		Expect(last.Note).To(Equal("Rewritten as a thread"))
		Expect(last.Creator).To(Equal(models.PostVersionCreatorAssistant))

		resp := call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": res.PreviousVersionNumber})
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		var restored struct {
			Post models.Post `json:"post"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
		Expect(restored.Post.Content).To(Equal(longBody))
		Expect(restored.Post.PlatformPostType).To(Equal("text-post"))
	})

	It("refuses a rewrite of a body that changed since it was written, and saves nothing", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		svc := threadsplit.New(db, repository.NewPostRepository(db), repository.NewPlatformRepository(db),
			repository.NewPostAttachmentRepository(db), repository.NewPostLogRepository(db), nil)

		_, err := svc.Split(tenantCtx(), p.ID, threadsplit.Options{
			Actor: userID, Trigger: threadsplit.TriggerAssistant, Body: "Old hook.\n\n***\n\nOld idea.",
			Source: &threadsplit.Source{Content: "The body before an edit.", PlatformID: splitThreadsPlatform},
		})
		Expect(err).To(MatchError(threadsplit.ErrPostChanged))
		live, err := repository.NewPostRepository(db).GetByID(tenantCtx(), p.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(live.Content).To(Equal(longBody))
		Expect(live.PlatformPostType).To(Equal("text-post"))
	})

	It("returns 401 without a session", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		req := httptest.NewRequest("POST", "/api/posts/"+p.ID+"/thread/split", nil)
		resp, err := app.Test(req, -1)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnauthorized))
	})

	It("returns 422 no_post_type for a post with no post type", func() {
		p := createPost(splitThreadsPlatform, "", longBody)
		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(errorCode(resp)).To(HaveKeyWithValue("code", "no_post_type"))
	})

	It("returns 409 post_locked for a scheduled post", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		_, err := db.NewUpdate().Table("posts").Set("status = ?", models.PostStatusScheduled).
			Where("id = ?", p.ID).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())

		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
		Expect(errorCode(resp)).To(HaveKeyWithValue("code", "post_locked"))
	})

	It("returns 409 already_thread for a thread", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		split(p.ID)
		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusConflict))
		Expect(errorCode(resp)).To(HaveKeyWithValue("code", "already_thread"))
	})

	It("returns 422 thread_unsupported on a platform without threads", func() {
		p := createPost(splitFacebookPlatform, "text-post", longBody)
		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(errorCode(resp)).To(HaveKeyWithValue("code", "thread_unsupported"))
	})

	It("makes a planned post with a body a draft thread, as every write of a body does", func() {
		p := createPost(splitThreadsPlatform, "text-post", longBody)
		_, err := db.NewUpdate().TableExpr("posts").Set("status = ?", models.PostStatusPlanned).
			Where("id = ?", p.ID).Exec(tenantCtx())
		Expect(err).NotTo(HaveOccurred())

		resp, out := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
		Expect(out.Post.Status).To(Equal(models.PostStatusDraft))
		var stored models.Post
		Expect(db.NewSelect().Model(&stored).Where("id = ?", p.ID).Scan(tenantCtx())).To(Succeed())
		Expect(stored.Status).To(Equal(models.PostStatusDraft))
		Expect(stored.PlatformPostType).To(Equal(models.PostTypeThread))

		// The status change is in the post's history, as an edit's is.
		logs, err := repository.NewPostLogRepository(db).ListByPostID(tenantCtx(), p.ID, 50)
		Expect(err).NotTo(HaveOccurred())
		Expect(logs).To(ContainElement(SatisfyAll(
			HaveField("EventType", models.PostLogEventStateTransition),
			HaveField("FromStatus", HaveValue(Equal(models.PostStatusPlanned))),
			HaveField("ToStatus", HaveValue(Equal(models.PostStatusDraft))),
		)))
	})

	It("refuses a single post with breaks in it at ready, as a thread_breaks_in_single_post", func() {
		broken := "One.\n\n***\n\nTwo."
		refused := func(resp *http.Response) {
			GinkgoHelper()
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			var body map[string]any
			Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
			Expect(body["platform_validation"]).To(HaveKey(splitXPlatform))
			Expect(body["platform_validation"].(map[string]any)[splitXPlatform]).
				To(ContainElement(HaveKeyWithValue("rule", "thread_breaks_in_single_post")))
		}

		// Marking a draft ready.
		p := createPost(splitXPlatform, "text-post", broken)
		refused(call("PUT", "/api/posts/"+p.ID, fiber.Map{
			"campaign_id": campaignID, "platform_id": splitXPlatform, "platform_post_type": "text-post",
			"title": p.Title, "content": broken, "cta_type": "none", "status": models.PostStatusReadyForPublish,
		}))
		// Creating it ready.
		refused(call("POST", "/api/posts", fiber.Map{
			"campaign_id": campaignID, "platform_id": splitXPlatform, "platform_post_type": "text-post",
			"title": "Broken", "content": broken, "cta_type": "none", "status": models.PostStatusReadyForPublish,
		}))
		// The same body as a thread is fine.
		resp := call("PUT", "/api/posts/"+p.ID, fiber.Map{
			"campaign_id": campaignID, "platform_id": splitXPlatform, "platform_post_type": models.PostTypeThread,
			"title": p.Title, "content": broken, "cta_type": "none", "status": models.PostStatusReadyForPublish,
		})
		body, _ := io.ReadAll(resp.Body)
		Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(body))
	})

	It("returns 422 fits_one_post for a short post", func() {
		p := createPost(splitXPlatform, "text-post", "Short and sweet.")
		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		Expect(errorCode(resp)).To(HaveKeyWithValue("code", "fits_one_post"))
	})

	It("returns 422 thread_too_long with the count past the post cap", func() {
		body := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 50)+"\n\n", 30))
		p := createPost(splitXPlatform, "text-post", body)

		resp, _ := split(p.ID)
		Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
		got := errorCode(resp)
		Expect(got).To(HaveKeyWithValue("code", "thread_too_long"))
		Expect(got).To(HaveKeyWithValue("posts", BeNumerically(">", 25)))
		Expect(got).To(HaveKeyWithValue("max_posts", BeNumerically("==", 25)))

		// Nothing was written.
		var stored models.Post
		Expect(db.NewSelect().Model(&stored).Where("id = ?", p.ID).Scan(tenantCtx())).To(Succeed())
		Expect(stored.Content).To(Equal(body))
		Expect(stored.PlatformPostType).To(Equal("text-post"))
	})

	Describe("duplicating into a thread", func() {
		It("splits a long Facebook post cloned to X, and the copy passes the ready gate", func() {
			src := createPost(splitFacebookPlatform, "text-post", longBody)

			resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{
				"target_platform_id": splitXPlatform, "target_post_type": models.PostTypeThread,
			})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			var cp models.Post
			Expect(json.NewDecoder(resp.Body).Decode(&cp)).To(Succeed())
			Expect(cp.PlatformPostType).To(Equal(models.PostTypeThread))
			Expect(len(cp.ThreadSegments)).To(BeNumerically(">=", 4))
			Expect(splitWords(cp.Content)).To(Equal(strings.Fields(longBody)))
			Expect(strings.Count(cp.Content, "\n***\n")).To(Equal(len(cp.ThreadSegments) - 1))

			resp = call("PUT", "/api/posts/"+cp.ID, fiber.Map{
				"campaign_id": campaignID, "platform_id": cp.PlatformID, "platform_post_type": cp.PlatformPostType,
				"title": cp.Title, "content": cp.Content, "cta_type": "none", "status": models.PostStatusReadyForPublish,
			})
			body, _ := io.ReadAll(resp.Body)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(body))
		})

		It("copies a post that fits one post as a single post, without a divider, which passes the ready gate", func() {
			for _, content := range []string{"Short and sweet.", "Short and sweet.\n\n***"} {
				src := createPost(splitFacebookPlatform, "text-post", content)

				resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{
					"target_platform_id": splitXPlatform, "target_post_type": models.PostTypeThread,
				})
				Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
				var cp models.Post
				Expect(json.NewDecoder(resp.Body).Decode(&cp)).To(Succeed())
				Expect(cp.PlatformPostType).To(Equal("text-post"))
				Expect(cp.Content).To(Equal("Short and sweet."))
				Expect(cp.ThreadSegments).To(BeEmpty())

				resp = call("PUT", "/api/posts/"+cp.ID, fiber.Map{
					"campaign_id": campaignID, "platform_id": cp.PlatformID, "platform_post_type": cp.PlatformPostType,
					"title": cp.Title, "content": cp.Content, "cta_type": "none", "status": models.PostStatusReadyForPublish,
				})
				body, _ := io.ReadAll(resp.Body)
				Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(body))
			}
		})

		It("fails with 422 thread_too_long past the post cap", func() {
			body := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 50)+"\n\n", 30))
			src := createPost(splitFacebookPlatform, "text-post", body)

			resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{
				"target_platform_id": splitXPlatform, "target_post_type": models.PostTypeThread,
			})
			Expect(resp.StatusCode).To(Equal(fiber.StatusUnprocessableEntity))
			Expect(errorCode(resp)).To(HaveKeyWithValue("code", "thread_too_long"))
		})

		// Two 350-character paragraphs: two posts on Threads, four on X.
		twoParagraphs := strings.Repeat("a", 349) + ".\n\n" + strings.Repeat("b", 349) + "."

		It("keeps media on its post when the copy has the same posts", func() {
			src := createPost(splitThreadsPlatform, models.PostTypeThread, twoParagraphs)
			seedAttachment(src.ID, 0, new(1))

			resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			var cp models.Post
			Expect(json.NewDecoder(resp.Body).Decode(&cp)).To(Succeed())
			Expect(cp.ThreadSegments).To(HaveLen(2))
			Expect(segmentIndexes(cp.ID)).To(Equal([]*int{new(1)}))
		})

		It("puts media on the first post when the target splits the thread differently", func() {
			src := createPost(splitThreadsPlatform, models.PostTypeThread, twoParagraphs)
			seedAttachment(src.ID, 0, new(1))

			resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{"target_platform_id": splitXPlatform})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			var cp models.Post
			Expect(json.NewDecoder(resp.Body).Decode(&cp)).To(Succeed())
			Expect(cp.PlatformPostType).To(Equal(models.PostTypeThread))
			Expect(cp.ThreadSegments).To(HaveLen(4))
			Expect(segmentIndexes(cp.ID)).To(Equal([]*int{nil}))
		})

		It("keeps a thread's own breaks when cloning it as a thread", func() {
			src := createPost(splitXPlatform, models.PostTypeThread, "First.\n\n***\n\nSecond.")

			resp := call("POST", "/api/posts/"+src.ID+"/clone", fiber.Map{})
			Expect(resp.StatusCode).To(Equal(fiber.StatusCreated))
			var cp models.Post
			Expect(json.NewDecoder(resp.Body).Decode(&cp)).To(Succeed())
			Expect(cp.Content).To(Equal(src.Content))
			Expect(cp.ThreadSegments).To(Equal(models.ThreadSegments{{Content: "First."}, {Content: "Second."}}))
		})
	})

	Describe("joining a thread into one post", func() {
		join := func(id string, opts threadsplit.JoinOptions) (*threadsplit.JoinResult, error) {
			svc := threadsplit.New(db, repository.NewPostRepository(db), repository.NewPlatformRepository(db),
				repository.NewPostAttachmentRepository(db), repository.NewPostLogRepository(db), hub)
			return svc.Join(tenantCtx(), id, opts)
		}

		It("makes a split thread the text post it was, and one restore undoes it", func() {
			p := createPost(splitThreadsPlatform, "text-post", longBody)
			_, splitOut := split(p.ID)

			res, err := join(p.ID, threadsplit.JoinOptions{Actor: userID, Trigger: threadsplit.TriggerAssistant, Body: "One post now."})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Post.Content).To(Equal("One post now."))
			Expect(res.Post.PlatformPostType).To(Equal("text-post"))
			Expect(res.Post.ThreadSegments).To(BeEmpty())
			// The thread is already the latest version, so it isn't saved
			// again.
			Expect(res.PreviousVersionNumber).To(Equal(splitOut.VersionNumber))
			Expect(res.VersionNumber).To(Equal(splitOut.VersionNumber + 1))

			versions, err := repository.NewPostVersionRepository(db).ListByPostID(tenantCtx(), p.ID)
			Expect(err).NotTo(HaveOccurred())
			last := versions[len(versions)-1]
			Expect(last.Note).To(Equal(threadsplit.JoinNote))
			Expect(last.PlatformPostType).To(Equal("text-post"))
			Expect(last.Creator).To(Equal(models.PostVersionCreatorAssistant))
			logs, err := repository.NewPostLogRepository(db).ListByPostID(tenantCtx(), p.ID, 50)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).To(ContainElement(HaveField("EventType", models.PostLogEventThreadJoined)))

			resp := call("POST", "/api/posts/"+p.ID+"/restore", fiber.Map{"version_number": res.PreviousVersionNumber})
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK))
			var restored struct {
				Post models.Post `json:"post"`
			}
			Expect(json.NewDecoder(resp.Body).Decode(&restored)).To(Succeed())
			Expect(restored.Post.PlatformPostType).To(Equal(models.PostTypeThread))
			Expect(restored.Post.ThreadSegments).To(HaveLen(3))
		})

		It("drops the dividers of a thread joined as it is, saving the thread first, and passes the ready gate", func() {
			p := createPost(splitXPlatform, models.PostTypeThread, "One.\n\n***\n\nTwo.")

			res, err := join(p.ID, threadsplit.JoinOptions{Actor: userID, Trigger: threadsplit.TriggerAPI})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Post.Content).To(Equal("One.\n\nTwo."))
			Expect(res.Post.PlatformPostType).To(Equal("text-post"))
			before, err := repository.NewPostVersionRepository(db).GetByPostIDAndVersionNumber(tenantCtx(), p.ID, res.PreviousVersionNumber)
			Expect(err).NotTo(HaveOccurred())
			Expect(before.Content).To(Equal("One.\n\n***\n\nTwo."))
			Expect(before.PlatformPostType).To(Equal(models.PostTypeThread))

			resp := call("PUT", "/api/posts/"+p.ID, fiber.Map{
				"campaign_id": campaignID, "platform_id": splitXPlatform, "platform_post_type": res.Post.PlatformPostType,
				"title": p.Title, "content": res.Post.Content, "cta_type": "none", "status": models.PostStatusReadyForPublish,
			})
			body, _ := io.ReadAll(resp.Body)
			Expect(resp.StatusCode).To(Equal(fiber.StatusOK), string(body))
		})

		It("makes a thread with images an image post, its media no longer pinned to a post", func() {
			p := createPost(splitXPlatform, models.PostTypeThread, "One.\n\n***\n\nTwo.")
			seedAttachment(p.ID, 0, new(1))

			res, err := join(p.ID, threadsplit.JoinOptions{Actor: userID, Trigger: threadsplit.TriggerAPI})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Post.PlatformPostType).To(Equal("image-post"))
			Expect(segmentIndexes(p.ID)).To(Equal([]*int{nil}))
		})

		It("tells the post's subscribers it was joined", func() {
			p := createPost(splitXPlatform, models.PostTypeThread, "One.\n\n***\n\nTwo.")
			events, unsubscribe, err := hub.Subscribe(tenantCtx(), eventhub.SubscribeOpts{
				UserID: userID, Topics: []string{"entity:post:" + p.ID},
			})
			Expect(err).NotTo(HaveOccurred())
			defer unsubscribe()

			res, err := join(p.ID, threadsplit.JoinOptions{Actor: userID, Trigger: threadsplit.TriggerAPI})
			Expect(err).NotTo(HaveOccurred())
			var ev eventhub.Event
			Eventually(events).Should(Receive(&ev))
			Expect(ev.Type).To(Equal("post.thread_joined"))
			Expect(ev.Payload).To(Equal(map[string]any{
				"postType":              "text-post",
				"previousVersionNumber": res.PreviousVersionNumber,
				"versionNumber":         res.VersionNumber,
			}))
		})

		It("refuses a single post, and a thread changed since it was rewritten", func() {
			single := createPost(splitXPlatform, "text-post", "Just one.")
			_, err := join(single.ID, threadsplit.JoinOptions{Actor: userID, Trigger: threadsplit.TriggerAPI})
			Expect(err).To(MatchError(threadsplit.ErrNotThread))

			p := createPost(splitXPlatform, models.PostTypeThread, "One.\n\n***\n\nTwo.")
			_, err = join(p.ID, threadsplit.JoinOptions{
				Actor: userID, Trigger: threadsplit.TriggerAssistant, Body: "Joined.",
				Source: &threadsplit.Source{Content: "An older thread.", PlatformID: splitXPlatform},
			})
			Expect(err).To(MatchError(threadsplit.ErrPostChanged))
			live, err := repository.NewPostRepository(db).GetByID(tenantCtx(), p.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(live.PlatformPostType).To(Equal(models.PostTypeThread))
		})
	})
})
