//go:build integration

package integration_test

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/firebase/genkit/go/genkit"
	"github.com/firebase/genkit/go/plugins/anthropic"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/post_assistant"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/vendors/llm"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
)

var _ = Describe("Post assistant flow", Ordered, func() {
	var (
		ctx         context.Context
		db          *bun.DB
		userID      string
		campaignID  string
		postRepo    repository.PostRepository
		versionRepo repository.PostVersionRepository
		messageRepo repository.AssistantMessageRepository
		callback    func(ctx context.Context, req postTurn, onEvent assistant.OnEventFunc) (*post_assistant.PostAssistantResponse, error)

		platformID = "AXqWG7U2qnpt" // seeded LinkedIn platform (Sqid)
	)

	BeforeAll(func() {
		apiKey := os.Getenv("ANTHROPIC_API_KEY")
		if apiKey == "" {
			Skip("ANTHROPIC_API_KEY not set — skipping post assistant integration tests")
		}

		ctx = tenantCtx()
		db = mustOpenIntegrationDB()

		// Wire up every repository the flow consumes.
		tagRepo := repository.NewTagRepository(db)
		assetRepo := repository.NewAssetRepository(db, tagRepo, repository.NewAssetFileRepository(db))
		chunksRepo := repository.NewAssetChunksRepository(db)
		platformRepo := repository.NewPlatformRepository(db)
		campaignTypeRepo := repository.NewCampaignTypeRepository(db)
		campaignRepo := repository.NewCampaignRepository(db, tagRepo, platformRepo, campaignTypeRepo)
		postRepo = repository.NewPostRepository(db)
		versionRepo = repository.NewPostVersionRepository(db)
		messageRepo = repository.NewAssistantMessageRepository(db)

		// Seed user.
		var err error
		userID, err = models.NewID()
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewInsert().Model(&models.Account{
			ID:           userID,
			Email:        "pa-integration@test.local",
			PasswordHash: "placeholder",
			Name:         "Post Assistant Tester",
		}).Exec(ctx)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.NewInsert().Model(&models.User{
			ID:        userID,
			AccountID: userID,
			TenantID:  models.DefaultTenantID,
			Name:      "Post Assistant Tester",
			Email:     "pa-integration@test.local",
		}).Exec(ctx)
		Expect(err).NotTo(HaveOccurred())

		// Seed a campaign with everything the assistant prompt expects.
		start := time.Now().UTC().Truncate(24 * time.Hour)
		end := start.Add(14 * 24 * time.Hour)
		estCount := 6
		campaignID, err = models.NewID()
		Expect(err).NotTo(HaveOccurred())
		Expect(campaignRepo.Create(ctx, &models.Campaign{
			ID:                 campaignID,
			Name:               "Integration Test Campaign",
			Description:        "Campaign for testing the post assistant flow.",
			TargetPersona:      "Backend engineers evaluating Go for AI workloads.",
			KeyMessages:        "Static types, single-binary deploys, goroutine concurrency.",
			ToneGuidelines:     "Confident, technical, no marketing fluff.",
			CampaignTypeID:     "Uk",
			Status:             models.StatusDraft,
			Language:           "en",
			TargetPlatforms:    models.CampaignPlatforms{{ID: platformID, PostTypes: []string{"text-post", "article"}}},
			EstimatedPostCount: &estCount,
			StartDate:          &start,
			EndDate:            &end,
			CreatedBy:          userID,
		})).To(Succeed())

		// Initialise Genkit with the native Anthropic plugin and register
		// the post assistant flow. Returns the same callback the HTTP
		// handler would use in production.
		g := genkit.Init(ctx, genkit.WithPlugins(&anthropic.Anthropic{}))
		modelID := os.Getenv("MODEL_ID")
		if modelID == "" {
			modelID = "claude-haiku-4-5-20251001"
		}
		planningModelID := os.Getenv("PLANNING_MODEL_ID")
		if planningModelID == "" {
			planningModelID = "claude-haiku-4-5-20251001"
		}
		// The orchestrator runs on the planning model, the editPost writer on
		// the generation one; seed the resolver so both resolve.
		initModelConfig(ctx, modelID, planningModelID)
		repos := post_assistant.PostAssistantRepos{
			Posts:     postRepo,
			Assets:    assetRepo,
			Chunks:    chunksRepo,
			Campaigns: campaignRepo,
			Versions:  versionRepo,
			Platforms: platformRepo,
		}
		split := threadsplit.New(db, postRepo, platformRepo, repository.NewPostAttachmentRepository(db), repository.NewPostLogRepository(db), nil)
		pack, err := post_assistant.NewPack(g, post_assistant.PostAssistantFlowConfig{Provider: llm.NewProvider(), ThreadSplit: split}, repos)
		Expect(err).NotTo(HaveOccurred())
		callback = postCallback(newAssistant(g, assistant.Repos{Messages: messageRepo, Proposals: repository.NewAssistantProposalRepository(db)}, pack))
	})

	AfterEach(func() {
		// Cleared between tests so each spec starts with a fresh post.
		_, _ = db.NewDelete().TableExpr("assistant_messages").Where("scope_kind = 'post'").Exec(ctx)
		_, _ = db.NewDelete().TableExpr("post_versions").Where("1 = 1").Exec(ctx)
		_, _ = db.NewDelete().TableExpr("posts").Where("campaign_id = ?", campaignID).Exec(ctx)
	})

	AfterAll(func() {
		if db == nil {
			return
		}
		_, _ = db.NewDelete().TableExpr("posts").Where("campaign_id = ?", campaignID).Exec(ctx)
		_, _ = db.NewDelete().TableExpr("campaigns").Where("id = ?", campaignID).Exec(ctx)
		_, _ = db.NewDelete().TableExpr("users").Where("id = ?", userID).Exec(ctx)
	})

	// seedPostOn inserts a fresh post of postType on a platform with the
	// given Markdown content and returns its ID.
	seedPostOn := func(platform, postType, content string) string {
		id, err := models.NewID()
		Expect(err).NotTo(HaveOccurred())
		Expect(postRepo.Create(ctx, &models.Post{
			ID:               id,
			CampaignID:       campaignID,
			PlatformID:       platform,
			PlatformPostType: postType,
			Title:            "Why Go for AI Engineering",
			Content:          content,
			MediaURLs:        models.StringSlice{},
			Status:           models.PostStatusDraft,
			CTAType:          models.CTATypeNone,
			UsedAssetIDs:     models.StringSlice{},
			CreatedBy:        userID,
		})).To(Succeed())
		return id
	}
	// seedPost inserts a fresh LinkedIn text post.
	seedPost := func(content string) string { return seedPostOn(platformID, "text-post", content) }

	Describe("edit mode", func() {
		It("shortens the post and persists the change with a version snapshot", func() {
			postID := seedPost(`# Why Go for AI Engineering

Go is a great choice for AI engineering for many reasons. The language has strong static typing which catches schema mismatches before they reach production. Goroutines provide a natural concurrency model that suits the parallel tool calls and streaming that AI features demand. Single-binary deploys keep operational overhead low. And the dependency graph stays small, which reduces the supply-chain attack surface.

This post explores each of these benefits in detail and explains why teams shipping production AI features should consider Go alongside Python.`)

			resp, err := callback(ctx, postTurn{
				PostID:      postID,
				Instruction: "Cut this post in half. Keep the same meaning but make it much shorter and tighter.",
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp).NotTo(BeNil())

			Expect(resp.Action).To(Equal("edited"))
			Expect(resp.UpdatedContent).NotTo(BeEmpty(), "updatedContent should carry the rewritten Markdown")
			Expect(resp.Explanation).NotTo(BeEmpty(), "explanation should describe the change")

			// Persisted post should now have the assistant's content.
			persisted, err := postRepo.GetByID(ctx, postID)
			Expect(err).NotTo(HaveOccurred())
			Expect(persisted.Content).To(Equal(resp.UpdatedContent))

			// Initial-version snapshot is created on the first assistant call;
			// the assistant's own edit may add a second one if it set
			// saveVersion=true (a structural rewrite typically does).
			versions, err := versionRepo.ListByPostID(ctx, postID)
			Expect(err).NotTo(HaveOccurred())
			Expect(versions).NotTo(BeEmpty(), "at least the initial-version snapshot must exist")
			Expect(versions[0].Content).NotTo(BeEmpty(), "initial version should hold the pre-edit content")
		})
	})

	Describe("threads", func() {
		const (
			xPlatform       = "81mUCmc2xsKd" // X: 280 characters a post
			threadsPlatform = "pQ4yxT3SuE57" // Threads: 500 characters a post
		)
		fourPosts := strings.Join([]string{
			"Go gives AI teams static types that catch schema drift before production does.",
			"Goroutines fit the parallel tool calls and token streams an AI feature makes.",
			"A single binary deploys anywhere, with no interpreter or virtualenv to babysit.",
			"Try Go for your next AI service, and keep Python for the notebooks.",
		}, "\n\n***\n\n")

		for _, instruction := range []string{"Make it punchier.", "Fix any typos.", "Translate it to Spanish."} {
			It("keeps a 4-post X thread at 4 posts within 280 characters: "+instruction, func() {
				postID := seedPostOn(xPlatform, models.PostTypeThread, fourPosts)
				resp, err := callback(ctx, postTurn{PostID: postID, Instruction: instruction}, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.Action).To(Equal("edited"))
				posts := platforms.SplitThread(resp.UpdatedContent, 280)
				Expect(posts).To(HaveLen(4), resp.UpdatedContent)
				for _, p := range posts {
					Expect(platforms.VisibleLen(p.Content)).To(BeNumerically("<=", 280), p.Content)
				}
				persisted, err := postRepo.GetByID(ctx, postID)
				Expect(err).NotTo(HaveOccurred())
				Expect(persisted.ThreadSegments).To(HaveLen(4))
			})
		}

		It("rewrites a 900-character Threads post as a thread of 2 to 4 posts, with a version", func() {
			body := strings.TrimSpace(strings.Repeat("Go keeps AI services simple: static types catch drift, goroutines carry the streams, and one binary deploys anywhere. ", 8))
			Expect(len([]rune(body))).To(BeNumerically(">", 880))
			postID := seedPostOn(threadsPlatform, "text-post", body)

			resp, err := callback(ctx, postTurn{PostID: postID, Instruction: "Turn this into a thread."}, nil)
			Expect(err).NotTo(HaveOccurred())
			persisted, err := postRepo.GetByID(ctx, postID)
			Expect(err).NotTo(HaveOccurred())
			Expect(persisted.PlatformPostType).To(Equal(models.PostTypeThread), resp.Explanation)
			Expect(len(persisted.ThreadSegments)).To(SatisfyAll(BeNumerically(">=", 2), BeNumerically("<=", 4)), persisted.Content)
			for _, p := range persisted.ThreadSegments {
				Expect(platforms.VisibleLen(p.Content)).To(BeNumerically("<=", 500), p.Content)
			}
			versions, err := versionRepo.ListByPostID(ctx, postID)
			Expect(err).NotTo(HaveOccurred())
			Expect(versions[len(versions)-1].PlatformPostType).To(Equal(models.PostTypeThread))
		})
	})

	Describe("answer mode", func() {
		It("declines edits but answers an informational question via the explanation field", func() {
			postID := seedPost(`# Why Go for AI Engineering

Go's static typing catches schema mismatches at compile time. Goroutines give a natural concurrency model. Single-binary deploys minimise ops overhead.`)

			resp, err := callback(ctx, postTurn{
				PostID:      postID,
				Instruction: "Don't change the post. Just tell me roughly how many words this post has.",
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp).NotTo(BeNil())

			Expect(resp.Action).To(Equal("answered"), "informational request should not be treated as an edit")
			Expect(resp.UpdatedContent).To(BeEmpty(), "answer mode never writes to updatedContent")
			Expect(resp.Explanation).NotTo(BeEmpty(), "the answer to the user's question lives in explanation")

			// Post should be unchanged.
			persisted, err := postRepo.GetByID(ctx, postID)
			Expect(err).NotTo(HaveOccurred())
			Expect(persisted.Content).To(ContainSubstring("Go's static typing"))
		})
	})

	Describe("conversation history", func() {
		It("persists user and model turns so subsequent calls see prior context", func() {
			postID := seedPost(`# Quick Note

A short note about Go.`)

			_, err := callback(ctx, postTurn{
				PostID:      postID,
				Instruction: "Expand this into a single paragraph mentioning static typing.",
			}, nil)
			Expect(err).NotTo(HaveOccurred())

			msgs, err := messageRepo.ListRecent(ctx, models.AssistantScopePost, postID, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(msgs)).To(BeNumerically(">=", 2), "user instruction + model response should be persisted")

			// Find roles — order isn't guaranteed by the repo signature.
			var sawUser, sawModel bool
			for _, m := range msgs {
				switch m.Role {
				case "user":
					sawUser = true
					Expect(m.Content).To(ContainSubstring("static typing"))
				case "model":
					sawModel = true
					// The model turn is persisted as the JSON the complete event carried.
					Expect(strings.HasPrefix(strings.TrimSpace(m.Content), "{")).To(BeTrue(),
						"model turn should be stored as JSON for badge reconstruction on reload")
				}
			}
			Expect(sawUser).To(BeTrue())
			Expect(sawModel).To(BeTrue())
		})
	})

	Describe("SSE event stream", func() {
		It("emits explanation_delta and complete events for an edit", func() {
			postID := seedPost(`# Concise

A concise post about Go.`)

			var (
				gotExplanationDelta bool
				gotContentDelta     bool
				gotComplete         bool
				gotError            bool
				eventOrder          []assistant.SSEEventKind
			)
			onEvent := assistant.OnEventFunc(func(name assistant.SSEEventKind, _ any) {
				eventOrder = append(eventOrder, name)
				switch name {
				case assistant.SSEEventExplanationDelta:
					gotExplanationDelta = true
				case assistant.SSEEventKind(post_assistant.SSEEventContentDelta):
					gotContentDelta = true
				case assistant.SSEEventComplete:
					gotComplete = true
				case assistant.SSEEventError:
					gotError = true
				}
			})

			_, err := callback(ctx, postTurn{
				PostID:      postID,
				Instruction: "Make it about three sentences longer with concrete examples.",
			}, onEvent)
			Expect(err).NotTo(HaveOccurred())

			Expect(gotError).To(BeFalse(), "error event should not fire on the happy path")
			Expect(gotExplanationDelta).To(BeTrue(), "explanation_delta should fire as the model writes the explanation")
			// content_delta proves the editPost writer streams through to the
			// client.
			Expect(gotContentDelta).To(BeTrue(), "content_delta should stream the rewritten post content on an edit")
			Expect(gotComplete).To(BeTrue(), "complete event signals the canonical final response")

			// complete should be the last event emitted.
			Expect(eventOrder[len(eventOrder)-1]).To(Equal(assistant.SSEEventComplete))
		})
	})
})
