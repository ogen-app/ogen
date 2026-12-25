package server

import (
	"context"
	"expvar"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/adaptor"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers"
	pubzernio "github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/kernel/netguard"
	"github.com/ogen-app/ogen/src/transport/handlers"
	"github.com/ogen-app/ogen/src/usecase/assets"
	"github.com/ogen-app/ogen/src/usecase/assistantundo"
	"github.com/ogen-app/ogen/src/usecase/connectinvite"
	"github.com/ogen-app/ogen/src/usecase/feedback"
	"github.com/ogen-app/ogen/src/usecase/ideas"
	"github.com/ogen-app/ogen/src/usecase/linkpreview"
	"github.com/ogen-app/ogen/src/usecase/oauthlogin"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
	"github.com/ogen-app/ogen/src/usecase/post_actions/compose"
	"github.com/ogen-app/ogen/src/usecase/post_actions/liveedit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/withdraw"
	"github.com/ogen-app/ogen/src/usecase/savedviews"
	"github.com/ogen-app/ogen/src/usecase/viewresolve"
)

// linkPreviewTimeout bounds one outbound page fetch for a link preview.
const linkPreviewTimeout = 8 * time.Second

// registerRoutes mounts every HTTP handler. The API serves only /api/* (plus
// SSE and /debug/vars); the SPA is deployed separately.
//
// Fiber matches routes in registration order, so handlers sharing a path
// prefix keep their relative order: registerCampaignRoutes precedes
// registerPostRoutes (which also serves /api/campaigns/:campaign_id/posts),
// and within each function the order is deliberate.
func registerRoutes(app *fiber.App, d *deps) {
	registerBillingRoutes(app, d)
	registerNotificationRoutes(app, d)
	registerSystemRoutes(app, d)
	registerAuthRoutes(app, d)
	registerIntegrationRoutes(app, d)
	registerContentBankRoutes(app, d)
	registerCampaignRoutes(app, d)
	registerPostRoutes(app, d)
	registerAnalyticsRoutes(app, d)
}

// registerBillingRoutes serves the public pricing catalog, the in-app
// entitlement view, the owner's billing and plan change, the billing webhook,
// and usage metering.
func registerBillingRoutes(app *fiber.App, d *deps) {
	e := d.entitlements
	pricing := handlers.NewPricingHandler(e.resolver, d.r.tierVersionRepo, d.r.tierRepo, e.catalog, d.auth, e.limiter)
	// Always wired: with billing off the reads add nothing but the
	// complimentary flag of a tester's workspace.
	if d.billing != nil {
		pricing.WithBilling(d.billing)
	}
	pricing.Register(app)
	handlers.NewBillingHandler(d.billing, d.r.userRepo, d.r.accountRepo, pricing, d.auth).Register(app)
	handlers.NewUsageHandler(d.usage.events, d.usage.limits, d.usage.defaults, d.auth, d.cfg.UsageAdminToken).Register(app)
}

// billingGate is the gate for handlers that report it as data, or nil while
// billing is off.
func (d *deps) billingGate() handlers.BillingGate {
	if !d.billing.Enabled() {
		return nil
	}
	return d.r.billingRepo.Gated
}

// registerNotificationRoutes serves the ephemeral event stream, the durable
// per-user inbox, operator announcements, and the feedback users send back. The hub is shared with the
// internal gRPC server, so an operator tier change reaches open tabs.
func registerNotificationRoutes(app *fiber.App, d *deps) {
	r := d.r
	handlers.NewEventsHandler(d.hub, r.sessionRepo, d.auth, 0).Register(app)
	handlers.NewNotificationsHandler(r.notificationRepo, d.hub, r.sessionRepo, d.auth, 0).Register(app)
	handlers.NewAnnouncementsHandler(r.announcementRepo, r.tenantRepo, d.auth).Register(app)
	feedbackSvc := feedback.New(r.feedbackRepo, r.userRepo, d.cfg.SentryRelease).
		WithRatings(repository.NewAssistantRatingRepository(d.db))
	if d.activity.events != nil {
		feedbackSvc.WithRecentActivity(d.activity.events)
	}
	handlers.NewFeedbackHandler(feedbackSvc,
		d.store, d.cfg.StoragePublicRead, d.activity.recorder, d.auth).
		WithAttachments(r.feedbackRepo, r.pendingUploadRepo, d.clients.imagePreparer()).Register(app)
}

// registerSystemRoutes serves health, settings, the auto-publish allowlist and
// expvar counters. Secrets have no REST surface: they are managed only over
// the internal gRPC server.
func registerSystemRoutes(app *fiber.App, d *deps) {
	r := d.r
	handlers.NewHealthHandler(d.db, d.secretStore).Register(app)
	handlers.NewSettingsHandler(r.settingRepo, d.auth).Register(app)
	handlers.NewLanguagesHandler(r.campaignRepo, d.auth).Register(app)
	handlers.NewAutoPublishAllowlistHandler(r.autoPublishAllowlistRepo, d.auth).Register(app)
	app.Get("/debug/vars", d.auth, adaptor.HTTPHandler(expvar.Handler()))
}

// registerAuthRoutes serves users, sessions, signup, workspaces, password
// reset, invitations and the new-device login alert links.
func registerAuthRoutes(app *fiber.App, d *deps) {
	cfg, r, rec, lim := d.cfg, d.r, d.activity.recorder, d.entitlements.limiter
	// Secure cookies everywhere but debug mode, so localhost over plain HTTP
	// still works.
	secure := !cfg.Debug
	// Mirror the session cookie into the marketing site's signed-in hint. Mounted
	// before every route below that opens or ends a session.
	app.Use(handlers.SignedInHint(cfg.SessionCookieName, handlers.SignedInHintDomain(cfg.AppBaseURL)))
	handlers.NewUsersHandler(d.db, r.userRepo, r.accountRepo, r.settingRepo, d.auth, rec, lim).Register(app)

	sessions := handlers.NewSessionsHandler(r.userRepo, r.accountRepo, r.sessionRepo, cfg.SessionCookieName, secure, rec)
	sessions.SetLoginSecurity(d.svc.loginSecurity, cfg.DeviceCookieName)
	sessions.Register(app)
	tenants := handlers.NewTenantsHandler(d.svc.signup, r.tenantRepo, cfg.SessionCookieName, secure, d.auth, rec)
	tenants.SetLoginSecurity(d.svc.loginSecurity, cfg.DeviceCookieName)
	tenants.SetBillingGate(d.billingGate())
	tenants.SetUsers(r.userRepo)
	tenants.Register(app)
	handlers.NewSignupAccessHandler(d.svc.signupAccess).Register(app)
	handlers.NewLoginAlertsHandler(d.svc.loginSecurity).Register(app)
	google := handlers.NewGoogleAuthHandler(d.svc.googleLogin, r.sessionRepo, cfg.SessionCookieName, secure, rec)
	google.SetLoginSecurity(d.svc.loginSecurity, cfg.DeviceCookieName)
	tenants.ShareSignupThrottle(google)
	google.Register(app)
	methods := oauthlogin.NewMethods(d.db, r.accountIdentityRepo, r.sessionRepo)
	handlers.NewAccountAuthMethodsHandler(methods, r.accountRepo, d.auth, rec).Register(app)

	workspaces := handlers.NewWorkspacesHandler(d.db, r.workspaceRepo, r.userRepo, r.accountRepo, r.tenantRepo, r.sessionRepo, d.enqueuer, d.auth, rec)
	workspaces.SetBillingRequired(d.billing.Enabled())
	workspaces.SetWorkspaceCap(d.svc.signupAccess)
	workspaces.Register(app)
	handlers.NewPasswordResetHandler(d.db, r.userRepo, r.accountRepo, cfg.AppBaseURL, d.enqueuer, rec).Register(app)
	handlers.NewInvitationsHandler(d.db, r.userRepo, r.accountRepo, r.tenantRepo, r.invitationRepo, r.sessionRepo, cfg.AppBaseURL, cfg.SessionCookieName, secure, d.auth, handlers.InvitationsOptions{
		EmailJobs:        d.enqueuer,
		Limiter:          lim,
		Activity:         rec,
		LoginSecurity:    d.svc.loginSecurity,
		DeviceCookieName: cfg.DeviceCookieName,
	}).Register(app)
}

// registerIntegrationRoutes serves the Zernio integration, the Figma plugin
// (its own token-authenticated API plus the web app's approval and
// connection routes) and the public email endpoints (unsubscribe, Resend
// webhook). All are registered unconditionally and report themselves disabled
// until their secret is set.
func registerIntegrationRoutes(app *fiber.App, d *deps) {
	z, r := d.zernio, d.r
	handlers.NewZernioHandler(z.Integration, z.Bootstrapper, z.Settings, r.platformRepo, r.socialAccountRepo, r.postRepo, z.Worker, z.RateLimiter, d.auth, r.zernioConnectSessionRepo, d.cipher, d.cfg.AppBaseURL).
		WithLimiter(d.entitlements.limiter).WithAvatarLinks(d.store, d.cfg.StoragePublicRead).
		WithAccess(platformaccess.New(r.tenantGroupRepo)).
		WithTelegram(r.telegramChatRepo, repository.NewTelegramCodeSessionRepository(d.db), d.cfg.ZernioTelegramBot).
		WithBoards(pinterestboards.New(z.Integration.Client, r.socialAccountBoardRepo)).
		WithConnectInvites(&connectinvite.Service{
			DB:         d.db,
			Invites:    repository.NewConnectInviteRepository(d.db),
			Accounts:   r.socialAccountRepo,
			Tenants:    r.tenantRepo,
			Users:      r.userRepo,
			Sessions:   r.zernioConnectSessionRepo,
			Sealer:     d.cipher,
			AppBaseURL: d.cfg.AppBaseURL,
			Emails:     d.enqueuer,
			Hub:        d.hub,
			Activity:   d.activity.recorder,
		}, r.userRepo).Register(app)
	handlers.NewFigmaPluginHandler(handlers.FigmaPluginDeps{
		Pairing:       d.svc.plugins,
		AppBaseURL:    d.cfg.AppBaseURL,
		Tokens:        r.pluginTokenRepo,
		Users:         r.userRepo,
		Posts:         r.postRepo,
		Platforms:     r.platformRepo,
		Assets:        d.newAssetsHandler(),
		Attachments:   d.newPostAttachmentsHandler(),
		Activity:      d.activity.recorder,
		MaxVideoBytes: d.cfg.PluginMaxVideoBytes,

		PostAttachments: r.postAttachmentRepo,
		MediaPreviews:   r.mediaPreviewRepo,
		Storage:         d.store,
		URLs:            storage.NewClientURLs(d.cfg, d.store),
		Previews:        d.clients.previewRenderer(),
		BillingGate:     d.billingGate(),
	}).Register(app)
	handlers.NewFigmaConnectionsHandler(d.svc.plugins, r.userRepo, d.auth, d.activity.recorder).Register(app)
	d.email.Handler.Register(app)
	d.email.Webhook.Register(app)
	handlers.NewWeeklyReportEmailHandler(d.r.weeklyReportRepo, d.email.LinkSecret, d.auth).Register(app)
}

// registerContentBankRoutes serves assets (the three asset handlers share
// /api/content-bank/assets), brand materials and ideas. A disabled ingestion
// kind gets a true-nil enqueuer, so its upload fails fast (or, for PDF, the
// asset stays pending) instead of stranding work.
func registerContentBankRoutes(app *fiber.App, d *deps) {
	r, in, lim := d.r, d.ingest, d.entitlements.limiter
	var (
		imgJobs   handlers.ImageIngestEnqueuer
		audioJobs handlers.AudioIngestEnqueuer
	)
	if in.imageOn {
		imgJobs = d.enqueuer
	}
	if in.audioOn {
		audioJobs = d.enqueuer
	}

	d.newAssetsHandler().Register(app)
	handlers.NewAudioAssetsHandler(r.pieceRepo, r.assetFileRepo, r.audioExtractionRepo, r.audioSegmentRepo, r.utteranceRepo, d.store, d.db, audioJobs, d.auth, lim).
		SetBrandSources(d.brandSources()).
		Register(app)
	handlers.NewAssetsImageHandler(r.pieceRepo, r.assetFileRepo, r.imageExtractionRepo, r.imageBlockRepo, d.store, d.db, imgJobs, d.clients.imagePreparer(), d.usage.recorder, d.cfg.AltTextGenMaxChars, d.auth).Register(app)
	handlers.NewBrandHandler(r.brandRepo, d.store, d.auth, d.activity.recorder).Register(app)
	distill := handlers.NewBrandDistillHandler(d.brandDistill, r.brandRepo, d.auth, d.activity.recorder)
	distill.SetStorage(d.store, d.cfg.StoragePublicRead)
	distill.Register(app)
	// Before the ideas routes, so POST /api/ideas/compile wins over /:id.
	composer := compose.New(d.db, r.ideaRepo, r.campaignRepo, r.postIdeaRepo, r.postLogRepo, d.hub).WithSeries(r.seriesRepo).WithDrafter(ideaDrafter(d.genkit))
	handlers.NewIdeaPostsHandler(composer.Compile, r.postIdeaRepo, r.ideaRepo, r.postRepo, d.activity.recorder, d.auth).
		WithDraft(composer, d.cfg.DraftPostMax, d.genkit.IsAnthropicAvailable).
		Register(app)
	handlers.NewIdeasHandler(ideas.New(r.ideaRepo, r.userRepo), d.auth, d.activity.recorder).WithEventHub(d.hub).Register(app)
	handlers.NewSavedViewsHandler(savedviews.New(r.savedViewRepo, d.hub, ideas.NewSurface(r.ideaRepo), assets.NewSurface(r.pieceRepo)), r.userRepo, d.auth).Register(app)
	handlers.NewAssetAnalysesHandler(r.assetAnalysisRepo, r.ideaRepo, r.pieceRepo, r.campaignRepo, d.analysis, d.auth).Register(app)
	handlers.NewAssetIdeaDistillHandler(r.pieceRepo, d.analysis, d.auth, d.activity.recorder).Register(app)
	handlers.NewSeriesHandler(d.svc.series, d.auth, d.activity.recorder).Register(app)
}

// registerCampaignRoutes serves campaign types and campaigns. The read
// projections register before CampaignsHandler so the static /summaries
// route wins over /:id.
func registerCampaignRoutes(app *fiber.App, d *deps) {
	r, gk, rec := d.r, d.genkit, d.activity.recorder
	handlers.NewCampaignTypesHandler(r.campaignTypeRepo, d.auth).Register(app)
	handlers.NewCampaignReadHandler(d.svc.campaignOverview, d.svc.campaignSummaries, d.auth).Register(app)
	handlers.NewCampaignAssistantStateHandler(gk.CampaignState, d.auth).Register(app)
	handlers.NewCampaignGenerationHandler(r.campaignRepo, gk.GeneratePosts, d.cfg.GeneratePostsMax, gk.CheckBrief, gk.CheckPosts, gk.IsAnthropicAvailable, rec, d.auth).Register(app)
	handlers.NewCampaignsHandler(r.campaignRepo, r.campaignTypeRepo, d.auth, gk.GenerateDraft, gk.IsAnthropicAvailable, gk.EnrichBrief, handlers.CampaignsOptions{
		Limiter:        d.entitlements.limiter,
		Activity:       rec,
		Brands:         r.brandRepo,
		Withdraw:       d.svc.withdraw,
		Analysis:       d.analysis,
		LanguageChange: repository.NewLanguageChangeRepository(d.db),
	}).Register(app)
	handlers.NewCampaignPhasesHandler(r.campaignRepo, rec, d.auth).Register(app)
	handlers.NewAssistantProposalsHandler(gk.AnswerProposal, gk.IsAnthropicAvailable, rec, d.auth).Register(app)
	handlers.NewAssistantActionsHandler(assistantundo.New(d.db, r.actionRepo, r.campaignRepo).WithIdeas(r.ideaRepo).WithBrand(r.brandRepo).WithBrandLibrary(r.brandRepo).WithSeries(r.seriesRepo).WithPosts(r.postRepo).WithAutoPublish(r.autoPublishAllowlistRepo).WithAssets(r.pieceRepo, r.userRepo).Undo, rec, d.auth).Register(app)
	handlers.NewAssistantHandler(gk.RunAssistant, gk.IsAnthropicAvailable,
		viewresolve.New(r.entityTitleRepo, r.ideaRepo, r.pieceRepo, r.postRepo).WithThreads(r.assistantMessageRepo).Resolve, r.assistantMessageRepo, rec, d.auth).WithProposals(r.proposalRepo).Register(app)
}

// registerPostRoutes serves the platform and tag catalogs and everything
// under /api/posts. The focused post handlers register before PostsHandler,
// and attachments and notes after it.
func registerPostRoutes(app *fiber.App, d *deps) {
	r, gk, rec := d.r, d.genkit, d.activity.recorder
	handlers.NewPlatformsHandler(r.platformRepo, d.publishers(), r.autoPublishAllowlistRepo, r.postRepo, d.auth).
		WithAvatarLinks(d.store, d.cfg.StoragePublicRead).WithAccess(platformaccess.New(r.tenantGroupRepo)).Register(app)
	handlers.NewTagsHandler(r.tagRepo, d.auth).Register(app)

	handlers.NewPostActionsHandler(r.postRepo, d.svc.clone, d.svc.restore, d.svc.threadSplit, rec, d.auth).
		WithAvatarLinks(d.store, d.cfg.StoragePublicRead).Register(app)
	handlers.NewPostInsightsHandler(r.postRepo, gk.AssessPostQuality, r.postEvaluationRepo, r.postAnalyticsRepo, gk.IsAnthropicAvailable, rec, d.auth).
		WithQualityStatus(gk.PostQualityStatus).
		Register(app)
	handlers.NewPostVerificationHandler(r.postRepo, d.zernio.Integration.Client, r.socialAccountRepo, d.zernioProfileID, r.postAnalyticsRepo, r.postVersionRepo, d.hub, d.auth).
		WithQualityAuto(d.qualityAuto).
		Register(app)
	handlers.NewPostsHandler(r.postRepo, r.postVersionRepo, r.platformRepo, r.postAttachmentRepo, d.auth, handlers.PostsOptions{
		Brands:         r.brandRepo,
		Campaigns:      r.campaignRepo,
		PostLogs:       r.postLogRepo,
		Allowlist:      r.autoPublishAllowlistRepo,
		Jobs:           d.enqueuer,
		DB:             d.db,
		Schedule:       d.svc.schedule,
		Activity:       rec,
		OnBeforeDelete: deleteAttachmentBlobs(d.store, r.postAttachmentRepo),
		Storage:        d.store,
		PublicRead:     d.cfg.StoragePublicRead,
		Series:         d.svc.series,
		Withdraw:       d.svc.withdraw,
		Quality:        d.qualityAuto,
	}).WithLiveEdit(d.liveEditService()).WithAccess(platformaccess.New(r.tenantGroupRepo)).Register(app)
	handlers.NewPostLanguageHandler(r.postRepo, postLanguageRepo(r.postRepo), gk.RevisePost, gk.IsAnthropicAvailable, d.auth).Register(app)
	handlers.NewPostLogsHandler(r.postLogRepo, r.postRepo, d.auth).Register(app)
	handlers.NewLinkPreviewHandler(linkpreview.New(netguard.SafeClient(linkPreviewTimeout), netguard.ResolveAllowed), d.auth).Register(app)

	handlers.NewImagesHandler(d.store, d.auth).Register(app)
	d.newPostAttachmentsHandler().Register(app)
	handlers.NewPostNotesHandler(d.svc.notes, r.postRepo, d.auth, rec).Register(app)
}

// registerAnalyticsRoutes serves post analytics under their own /api/analytics
// group (the post overview and follower series from the DB, insight
// aggregates live-proxied to Zernio) and the activity daily reports.
func registerAnalyticsRoutes(app *fiber.App, d *deps) {
	d.analytics.Register(app)
	handlers.NewActivityHandler(d.svc.activityReport, d.auth).Register(app)
}

// newAssetsHandler builds the content-bank asset handler. A disabled ingestion
// kind gets a true-nil enqueuer, so its upload fails fast (or, for PDF, the
// asset stays pending) instead of stranding work. The handler holds no
// per-instance state, so the plugin API builds its own for image ingest.
func (d *deps) newAssetsHandler() *handlers.AssetsHandler {
	r, in := d.r, d.ingest
	var (
		pdfJobs handlers.PDFIngestEnqueuer
		docJobs handlers.DocumentIngestEnqueuer
		imgJobs handlers.ImageIngestEnqueuer
		reembed handlers.ImageReembedEnqueuer
	)
	if in.pdfOn {
		pdfJobs = d.enqueuer
	}
	if in.documentOn {
		docJobs = d.enqueuer
	}
	if in.imageOn {
		imgJobs, reembed = d.enqueuer, d.enqueuer
	}
	return handlers.NewAssetsHandler(r.pieceRepo, r.assetFileRepo, r.assetImageRepo, d.store, d.db, pdfJobs, d.enqueuer, in.firecrawl, docJobs, imgJobs, d.auth, in.embedCallbacks.OnMarkdownSave, handlers.AssetsOptions{
		Limiter:      d.entitlements.limiter,
		Chunks:       r.chunksRepo,
		ImageReembed: reembed,
		Analyses:     r.assetAnalysisRepo,
		PublicRead:   d.cfg.StoragePublicRead,
		BrandSources: d.brandSources(),
		Ideas:        d.assetIdeasSwitch(),
	})
}

// assetIdeasSwitch is the analysis service as the asset handler's ideas
// switch; nil when analysis is not wired, so the switch is saved alone.
func (d *deps) assetIdeasSwitch() handlers.AssetIdeasSwitch {
	if d.analysis == nil {
		return nil
	}
	return d.analysis
}

// newPostAttachmentsHandler builds the post attachments handler with
// attach-from-bank, attachment events and pending-upload tracking enabled. Stateless, so the plugin API builds its own.
func (d *deps) newPostAttachmentsHandler() *handlers.PostAttachmentsHandler {
	r := d.r
	return handlers.NewPostAttachmentsHandler(r.postAttachmentRepo, r.postRepo, d.store, d.clients.pdfRenderer(), d.clients.videoProber(), d.clients.imagePreparer(), d.usage.recorder, d.cfg.AltTextGenMaxChars, d.auth, d.entitlements.limiter).WithContentBank(r.pieceRepo).WithEventHub(d.hub).WithPendingUploads(r.pendingUploadRepo).WithPublicRead(d.cfg.StoragePublicRead)
}

// publishers lists the publishers the platforms handler reports on. The
// Zernio publisher resolves its API key per call, so it works once a key is
// set with no reboot.
func (d *deps) publishers() []publishers.Publisher {
	var pubs []publishers.Publisher
	if d.zernio.Integration != nil && d.zernio.Settings != nil {
		pubs = append(pubs, pubzernio.NewPublisher(d.zernio.Integration, d.r.socialAccountRepo, d.zernio.Settings))
	}
	return pubs
}

// deleteAttachmentBlobs removes a post's attachment objects from storage
// before the post row is deleted; FK cascade removes the attachment rows. The
// post's post-attachments/<id>/ folder goes too, which catches presigned
// video uploads that were never finalized into a row.
func deleteAttachmentBlobs(store storage.Storage, attachments repository.PostAttachmentRepository) func(ctx context.Context, postID string) error {
	return func(ctx context.Context, postID string) error {
		if store == nil {
			return nil
		}
		keys, err := attachments.ListS3KeysByPostID(ctx, postID)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if k == "" {
				continue
			}
			if err := store.Delete(ctx, k); err != nil {
				return err
			}
		}
		return store.DeletePrefix(ctx, storage.TenantKey(ctx, "post-attachments/"+postID+"/"))
	}
}

// postRemover deletes and withdraws posts for the assistant's repair fixes
// as the post endpoints do: files first, then the row with its Zernio copy.
type postRemover struct {
	blobs    func(ctx context.Context, postID string) error
	withdraw *withdraw.Service
	jobs     *queues.Enqueuer
}

func (r postRemover) Delete(ctx context.Context, post *models.Post, actor string) (bool, error) {
	if err := r.blobs(ctx, post.ID); err != nil {
		return false, err
	}
	return r.withdraw.DeletePost(ctx, post, actor, activity.SourceAssistant)
}

func (r postRemover) Cancel(ctx context.Context, postID, actor string) error {
	return r.jobs.EnqueueCancel(ctx, postID, queues.CancelTargetReadyForPublish, actor)
}

// liveEditService edits and deletes live posts through Zernio; nil while the
// Zernio integration isn't set up.
func (d *deps) liveEditService() *liveedit.Service {
	if d.zernio.Integration == nil || d.zernio.Integration.Client == nil {
		return nil
	}
	return &liveedit.Service{Zernio: d.zernio.Integration.Client, Posts: repository.NewLivePostRepository(d.db)}
}
