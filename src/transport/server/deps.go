package server

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant/packs"
	"github.com/ogen-app/ogen/src/genkit/flows/campaign_assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/content_plan"
	"github.com/ogen-app/ogen/src/genkit/flows/draft_post"
	"github.com/ogen-app/ogen/src/genkit/flows/enrich_brief"
	"github.com/ogen-app/ogen/src/genkit/flows/post_assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/post_quality"
	"github.com/ogen-app/ogen/src/infra/crypto/envelope"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/geoip"
	pubzernio "github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/secrets"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/jobs/outbox"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/config"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/transport/handlers"
	activityreport "github.com/ogen-app/ogen/src/usecase/activity/report"
	"github.com/ogen-app/ogen/src/usecase/assetanalysis"
	"github.com/ogen-app/ogen/src/usecase/assets"
	"github.com/ogen-app/ogen/src/usecase/avatarcopy"
	"github.com/ogen-app/ogen/src/usecase/billing"
	"github.com/ogen-app/ogen/src/usecase/branddistill"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/create"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/overview"
	"github.com/ogen-app/ogen/src/usecase/campaign_actions/summaries"
	"github.com/ogen-app/ogen/src/usecase/connectinvite"
	"github.com/ogen-app/ogen/src/usecase/ideas"
	"github.com/ogen-app/ogen/src/usecase/journeys"
	"github.com/ogen-app/ogen/src/usecase/loginsecurity"
	"github.com/ogen-app/ogen/src/usecase/marketing"
	"github.com/ogen-app/ogen/src/usecase/notes"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/oauthlogin"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
	"github.com/ogen-app/ogen/src/usecase/plugins"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/clone"
	"github.com/ogen-app/ogen/src/usecase/post_actions/compose"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/restore"
	"github.com/ogen-app/ogen/src/usecase/post_actions/schedule"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
	"github.com/ogen-app/ogen/src/usecase/post_actions/withdraw"
	"github.com/ogen-app/ogen/src/usecase/qualityauto"
	"github.com/ogen-app/ogen/src/usecase/savedviews"
	"github.com/ogen-app/ogen/src/usecase/series"
	"github.com/ogen-app/ogen/src/usecase/signupaccess"
	"github.com/ogen-app/ogen/src/usecase/tenant_actions/signup"
	"github.com/ogen-app/ogen/src/usecase/viewresolve"
)

// deps is the API server's wired object graph. server.New fills it in phases,
// each reading what earlier phases set, and the register*Routes functions
// build the HTTP handlers from it.
type deps struct {
	cfg         *config.Config
	db          *bun.DB
	analyticsDB *bun.DB
	secretStore secrets.Store
	cipher      *envelope.Cipher
	hub         eventhub.Hub
	r           *repos
	auth        fiber.Handler
	shutdown    *shutdownPlan

	entitlements entitlementDeps
	usage        usageDeps
	activity     activityDeps
	notifier     *notify.Service
	zernio       zernioRuntime
	store        storage.Storage
	clients      grpcClients
	ingest       ingestion
	email        emailRuntime
	enqueuer     *queues.Enqueuer
	analysis     *assetanalysis.Service
	billing      *billing.Service
	brandDistill *branddistill.Service
	qualityAuto  *qualityauto.Service
	svc          services
	genkit       *genkitRuntime
	// analytics serves /api/analytics; the assistant reads through its
	// service, sharing the handler's baseline cache.
	analytics *handlers.AnalyticsHandler
}

// services are the use cases shared between REST handlers and the assistant
// tools, so both paths run the same validation and persistence.
type services struct {
	// journeys runs the automated email sequences a signup enrols in.
	journeys          *journeys.Service
	campaignOverview  *overview.Service
	campaignSummaries *summaries.Service
	activityReport    *activityreport.Service
	clone             *clone.Service
	pieces            *piece.Service
	drift             *drift.Service
	adapt             *adapt.Service
	restore           *restore.Service
	threadSplit       *threadsplit.Service
	schedule          *schedule.Service
	notes             *notes.Service
	series            *series.Service
	signup            *signup.Service
	signupAccess      *signupaccess.Service
	loginSecurity     *loginsecurity.Service
	googleLogin       *oauthlogin.Service // nil while Google sign-in is not configured
	plugins           *plugins.Service
	withdraw          *withdraw.Service
	connectInvites    *connectinvite.Service
}

func newDeps(db, analyticsDB *bun.DB, cfg *config.Config, secretStore secrets.Store, cipher *envelope.Cipher, hub eventhub.Hub, plan *shutdownPlan) *deps {
	r := wireRepositories(db, analyticsDB)
	return &deps{
		cfg:         cfg,
		db:          db,
		analyticsDB: analyticsDB,
		secretStore: secretStore,
		cipher:      cipher,
		hub:         hub,
		r:           r,
		auth:        handlers.RequireAuth(r.sessionRepo, r.userRepo, cfg.SessionCookieName),
		shutdown:    plan,
	}
}

// phases returns the wiring steps in dependency order.
func (d *deps) phases() []func(context.Context) error {
	return []func(context.Context) error{
		d.initEntitlements,
		d.initMetering,
		d.initStorage,
		d.initGRPCClients,
		// After storage and image-service: the sync copies account pictures.
		d.startZernio,
		d.initIngestion,
		d.initBilling,
		d.initJobs,
		d.initJobRPC,
		d.initServices,
		d.initGenkit,
	}
}

func (d *deps) initEntitlements(context.Context) error {
	var err error
	d.entitlements, err = newEntitlements(d.cfg, d.r)
	return err
}

// initMetering wires usage metering, activity collection and the
// notification center. The recorders are nil when analytics is disabled.
func (d *deps) initMetering(context.Context) error {
	// A malformed USAGE_MODEL_PRICES or an unknown vendor fails boot before
	// anything is metered.
	if err := usage.ApplyModelPrices(d.cfg.UsageModelPrices); err != nil {
		return err
	}
	d.usage = initUsage(d.cfg, d.db, d.analyticsDB)
	d.activity = initActivity(d.cfg, d.analyticsDB)
	if d.usage.recorder != nil {
		d.shutdown.add(stageRecorders, closeWithin(5*time.Second, d.usage.recorder.Close))
	}
	if d.activity.recorder != nil {
		d.shutdown.add(stageRecorders, closeWithin(5*time.Second, d.activity.recorder.Close))
	}

	d.notifier = notify.New(d.r.notificationRepo, d.hub)
	// Near-limit crossings become inbox notifications for workspace owners.
	d.entitlements.limiter.WithNotifier(&limitNotifier{notify: d.notifier, users: d.r.userRepo}, d.cfg.EntitlementWarnThresholdPct)
	return nil
}

// startZernio starts the Zernio runtime. Ping, profile bootstrap and the sync
// worker run in the background, so boot never blocks on Zernio.
func (d *deps) startZernio(ctx context.Context) error {
	avatars := avatarcopy.New(repository.NewAvatarCopyRepository(d.db), d.store, d.clients.previewRenderer())
	d.zernio = initZernio(ctx, d.cfg, d.secretStore, d.r.settingRepo, d.r.socialAccountRepo, d.hub, d.usage.recorder, advisoryLock(d.db, zernioSyncLockKey), avatars, d.r.telegramChatRepo, d.r.connectInviteRepo)
	d.shutdown.add(stageIntegrations, func() error {
		d.zernio.shutdown()
		return nil
	})
	return nil
}

// zernioProfileID reads the current tenant's Zernio profile id on each call,
// so it works before the bootstrapper finishes and picks up a profile added
// later.
func (d *deps) zernioProfileID(ctx context.Context) (string, error) {
	id, _, err := d.zernio.Settings.Get(ctx, pubzernio.SettingProfileID)
	return id, err
}

func (d *deps) initStorage(context.Context) error {
	var err error
	d.store, err = storage.New(d.cfg)
	return err
}

func (d *deps) initGRPCClients(context.Context) error {
	var err error
	d.clients, err = newGRPCClients(d)
	return err
}

// initIngestion builds the embedder and the per-kind ingestion worker deps.
// The embedder is a reloadable wrapper that reports unavailable until a
// gemini_api_key is set, so it never blocks boot.
func (d *deps) initIngestion(ctx context.Context) error {
	slog.Info("genkit initialising", logging.AttrComponent, "genkit", "genkit_env", os.Getenv("GENKIT_ENV"))
	callbacks, embedder, err := initEmbedding(ctx, d.cfg, d.r.chunksRepo, d.r.pieceRepo, d.r.assetFileRepo, d.store, d.secretStore, d.usage.recorder)
	if err != nil {
		return err
	}
	d.ingest = newIngestion(d, callbacks, embedder)
	return nil
}

// ensureEnqueuer builds the enqueuer over the outbox once: billing enqueues
// through it and is wired before the jobs, so whichever comes first builds it.
func (d *deps) ensureEnqueuer() {
	if d.enqueuer == nil {
		d.enqueuer = queues.NewEnqueuer(outbox.NewWriter(d.db.DB))
	}
}

// connectInviteService builds the connect-link use case once: the owner and
// public endpoints and the connect-link sweep share it.
func (d *deps) connectInviteService() *connectinvite.Service {
	if d.svc.connectInvites == nil {
		d.ensureEnqueuer()
		d.svc.connectInvites = &connectinvite.Service{
			DB:         d.db,
			Invites:    d.r.connectInviteRepo,
			Accounts:   d.r.socialAccountRepo,
			Tenants:    d.r.tenantRepo,
			Users:      d.r.userRepo,
			Sealer:     d.cipher,
			AppBaseURL: d.cfg.AppBaseURL,
			Emails:     d.enqueuer,
			Results:    d.enqueuer,
			Notify:     d.notifier,
			Hub:        d.hub,
			Activity:   d.activity.recorder,
		}
	}
	return d.svc.connectInvites
}

// initJobs wires email (its jobs' halves run here), the enqueuer and the
// outbox relay. The jobs themselves run in river-service.
func (d *deps) initJobs(ctx context.Context) error {
	if err := RequireJobPipeline(ctx, d.cfg); err != nil {
		return err
	}
	r := d.r
	var err error
	prefs := marketing.New(d.db, r.emailTopicRepo, r.emailContactRepo, r.emailSuppressionRepo)
	d.email, err = initEmail(ctx, d.cfg, d.secretStore, r.emailTemplateRepo, r.emailSuppressionRepo, r.emailLogRepo, r.emailEventRepo, r.emailBodyRepo, r.userRepo, prefs, d.activity.recorder)
	if err != nil {
		return err
	}
	d.email.Deps.ReportPrefs = r.weeklyReportRepo
	d.email.Deps.Contacts = r.emailContactRepo
	d.email.Deps.Topics = r.emailTopicRepo
	d.email.Deps.Broadcasts = repository.NewEmailBroadcastRepository(d.db)
	d.ensureEnqueuer()
	d.svc.journeys = NewJourneys(d.db, d.enqueuer)
	d.email.Deps.Journeys = d.svc.journeys
	// Forwarded receipts reach Harbor through its webhook, so without a
	// Harbor webhook URL nothing is queued.
	if d.cfg.HarborWebhookURL != "" && d.cfg.ReceiptsInboundAddress != "" {
		d.email.Webhook.SetReceipts(d.cfg.ReceiptsInboundAddress, d.enqueuer)
	}
	d.email.Webhook.SetConnectInviteBounces(d.connectInviteService())
	if err := d.initRelay(ctx); err != nil {
		return err
	}
	d.analysis = newAssetAnalysis(d)
	d.brandDistill = newBrandDistill(d)
	d.qualityAuto = qualityauto.New(r.postQualityQueueRepo, r.tenantRepo, qualityauto.Config{
		Enabled:      d.cfg.QualityAutoEnabled,
		ReadyDelay:   d.cfg.QualityAutoReadyDelay,
		VersionDelay: d.cfg.QualityAutoVersionDelay,
		DraftedDelay: d.cfg.QualityAutoDraftedDelay,
	})
	return nil
}

func (d *deps) initServices(context.Context) error {
	r := d.r
	// A set's moves go through the single-post date rule, writing only the
	// date; a change of original brings every member in step with the new
	// original (drift.Rebase).
	dates := &update.Service{Posts: r.postRepo, Logs: r.postLogRepo, Campaigns: r.campaignRepo}
	pieces := piece.New(d.db, r.postRepo, r.contentPieceRepo).
		WithEvents(r.postLogRepo, d.hub).
		WithRebase(drift.Rebase).
		WithMoveDate(dates.MoveDate)
	d.svc = services{
		pieces:            pieces,
		campaignOverview:  overview.New(r.campaignRepo, r.postRepo, r.platformRepo).WithProblems(r.postIdeaRepo, r.dismissalRepo),
		campaignSummaries: summaries.New(r.postRepo),
		activityReport:    activityreport.New(r.postRepo, r.postLogRepo, r.campaignRepo, d.activity.events),
		// Deep-copies attachments in object storage so a clone and its source
		// have independent blob lifecycles.
		clone: clone.New(d.db, r.postRepo, r.postVersionRepo, r.postAttachmentRepo, r.platformRepo, r.postLogRepo, d.store, d.hub).
			WithAccess(platformaccess.New(r.tenantGroupRepo)).
			WithPieces(pieces),
		restore: restore.New(d.db, r.postRepo, r.postVersionRepo, r.postLogRepo, d.hub),
		// Breaks a long post into a thread; the post as it was is kept as a
		// version with its type, so a restore undoes it.
		threadSplit: threadsplit.New(d.db, r.postRepo, r.platformRepo, r.postAttachmentRepo, r.postLogRepo, d.hub),
		notes:       notes.New(r.postNoteRepo),
		series:      series.New(r.seriesRepo),
	}

	d.svc.schedule = schedule.New(d.db, r.postRepo, r.platformRepo, r.postAttachmentRepo, r.autoPublishAllowlistRepo, r.postLogRepo, d.enqueuer, d.hub)
	// Rejects ambiguous same-platform account selections at schedule time;
	// before the profile exists it defers to the submit worker's check.
	d.svc.schedule.SetAccountGate(r.socialAccountRepo, d.zernioProfileID)
	d.svc.schedule.SetBoardGate(pinterestboards.NewFromZernio(d.zernio.Integration.Client, r.socialAccountBoardRepo), r.campaignRepo)
	// Keeps a durable record of the content submitted to Zernio.
	d.svc.schedule.SetVersionSnapshot(r.postVersionRepo)
	// Every scheduled post gets its final quality assessment.
	d.svc.schedule.SetQualityAuto(d.qualityAuto)
	d.svc.restore.SetQualityAuto(d.qualityAuto)
	// A restore brings back the post type a version was saved with.
	d.svc.restore.SetPlatforms(r.platformRepo)
	d.svc.threadSplit.SetQualityAuto(d.qualityAuto)

	// Deleting a post or campaign withdraws its Zernio copies in the same
	// transaction.
	// The writer runs on the Genkit runtime, which is built after the
	// services: it is reached at call time.
	d.svc.drift = drift.New(d.db, r.platformRepo).
		WithCarrier(func(ctx context.Context, postID string, changes []textdiff.Change) (string, error) {
			if d.genkit == nil {
				return "", drift.ErrCarrierUnavailable
			}
			return d.genkit.CarryOver(ctx, postID, changes)
		})
	d.svc.adapt = adapt.New(d.db, r.postRepo, r.platformRepo, pieces, d.svc.clone, platformaccess.New(r.tenantGroupRepo),
		func(ctx context.Context, postID, platformID, postType string) (string, string, error) {
			if d.genkit == nil {
				return "", "", adapt.ErrWriterUnavailable
			}
			return d.genkit.AdaptCopy(ctx, postID, platformID, postType)
		},
		func(ctx context.Context) error {
			if d.genkit == nil {
				return nil
			}
			return d.genkit.EnforceSpend(ctx)
		}).
		WithWriterCheck(func() bool { return d.genkit != nil && d.genkit.CanAdapt() }).
		WithLimiter(d.entitlements.limiter)

	// A deleted post leaves its set in the same transaction.
	d.svc.withdraw = withdraw.New(d.db, r.postRepo, r.campaignRepo, r.postLogRepo, d.enqueuer, d.activity.recorder).
		WithPieces(pieces)

	d.analytics = handlers.NewAnalyticsHandler(r.postAnalyticsRepo, r.followerStatsRepo, r.postRepo, r.platformRepo, r.socialAccountRepo, r.campaignRepo, d.zernio.Integration.Client, d.zernioProfileID, d.auth).
		WithAvatarLinks(d.store, d.cfg.StoragePublicRead).
		WithPieces(r.contentPieceRepo)

	d.svc.signupAccess = NewSignupAccessService(d.db, d.cfg, d.enqueuer)
	d.svc.signup = signup.New(d.db, r.accountRepo, r.tenantRepo)
	d.svc.signup.SetAccess(d.svc.signupAccess, signup.InviteDeps{
		Invites:      repository.NewTenantInviteRepository(d.db),
		TierVersions: r.tierVersionRepo,
		Assignments:  r.tierAssignmentRepo,
	})
	d.svc.signup.SetJourneys(d.svc.journeys)
	d.svc.signup.SetBillingRequired(d.billing.Enabled())
	// Without a Harbor webhook URL no registration webhook jobs are queued.
	if d.cfg.HarborWebhookURL != "" {
		d.svc.signup.SetHarborEnqueuer(d.enqueuer)
	}

	// Only request handlers look up locations, so the database closes with the
	// other handler-only clients.
	geo := geoip.Open(d.cfg.GeoIPDBPath, splitCSV(d.cfg.GeoIPFeedPaths))
	d.shutdown.add(stageIntegrations, geo.Close)
	d.svc.loginSecurity = loginsecurity.New(loginsecurity.Deps{
		DB:         d.db,
		Devices:    r.knownDeviceRepo,
		Alerts:     r.loginAlertTokenRepo,
		Sessions:   r.sessionRepo,
		Users:      r.userRepo,
		Accounts:   r.accountRepo,
		Identities: r.accountIdentityRepo,
		Geo:        geo,
		Emails:     d.enqueuer,
		Activity:   d.activity.recorder,
		AppBaseURL: d.cfg.AppBaseURL,
	})

	d.svc.googleLogin = newGoogleLogin(d)

	d.svc.plugins = plugins.New(plugins.Deps{
		DB:       d.db,
		Pairings: r.pluginPairingRepo,
		Tokens:   r.pluginTokenRepo,
		Users:    r.userRepo,
		Cipher:   d.cipher,
		Notifier: d.notifier,
	})
	return nil
}

// initGenkit builds the hot-reloadable Anthropic flow runtime. Boot proceeds
// without an Anthropic key: the flow handlers answer 503 until one is set via
// the secrets API, which rebuilds the runtime on the next call.
func (d *deps) initGenkit(ctx context.Context) error {
	var err error
	d.genkit, err = newGenkitRuntime(ctx, d.genkitDeps(), d.secretStore)
	if err != nil {
		return err
	}
	d.analysis.SetAnalyzer(d.genkit.AnalyzeAsset)
	d.analysis.SetDistiller(d.genkit.DistillIdeas)
	d.brandDistill.SetFlows(d.genkit.brandDistillFlows())
	d.qualityAuto.SetRunner(autoAssessRunner(d.genkit))
	slog.Info("genkit flows registered", logging.AttrComponent, "genkit")
	return nil
}

// genkitDeps collects the repositories and config the genkit flows need.
func (d *deps) genkitDeps() genkitDeps {
	r := d.r
	views := viewresolve.New(r.entityTitleRepo, r.ideaRepo, r.pieceRepo, r.postRepo).WithThreads(r.assistantMessageRepo)
	return genkitDeps{
		cfg:      d.cfg,
		hub:      d.hub,
		embedder: d.ingest.embedder,
		contentPlanRepos: content_plan.ContentPlanRepos{
			Campaigns: r.campaignRepo,
			Assets:    r.pieceRepo,
			Chunks:    r.chunksRepo,
			Platforms: r.platformRepo,
			Ideas:     r.ideaRepo,
			Brands:    r.brandRepo,
			Series:    r.seriesRepo,
		},
		postAssistRepos: post_assistant.PostAssistantRepos{
			Posts:       r.postRepo,
			Assets:      r.pieceRepo,
			Chunks:      r.chunksRepo,
			Campaigns:   r.campaignRepo,
			Versions:    r.postVersionRepo,
			Logs:        r.postLogRepo,
			Platforms:   r.platformRepo,
			Settings:    r.settingRepo,
			Allowlist:   r.autoPublishAllowlistRepo,
			Attachments: r.postAttachmentRepo,
			Notes:       r.postNoteRepo,
			Brands:      r.brandRepo,
			Accounts:    r.socialAccountRepo,
		},
		postQualityRepos: post_quality.PostQualityRepos{
			Posts:        r.postRepo,
			Campaigns:    r.campaignRepo,
			Assets:       r.pieceRepo,
			Chunks:       r.chunksRepo,
			Platforms:    r.platformRepo,
			Evaluations:  r.postEvaluationRepo,
			PostLogs:     r.postLogRepo,
			Versions:     r.postVersionRepo,
			PostLanguage: postLanguageRepo(r.postRepo),
		},
		enrichBriefRepos: enrich_brief.EnrichBriefRepos{
			Campaigns:     r.campaignRepo,
			CampaignTypes: r.campaignTypeRepo,
			Brands:        r.brandRepo,
			Assets:        r.pieceRepo,
			Analyses:      r.assetAnalysisRepo,
		},
		campaignAssistRepos: campaign_assistant.CampaignAssistantRepos{
			Messages:    r.assistantMessageRepo,
			Campaigns:   r.campaignRepo,
			Posts:       r.postRepo,
			Assets:      r.pieceRepo,
			Chunks:      r.chunksRepo,
			Brands:      r.brandRepo,
			Proposals:   r.proposalRepo,
			Actions:     r.actionRepo,
			Platforms:   r.platformRepo,
			Analyses:    r.assetAnalysisRepo,
			Evaluations: r.postEvaluationRepo,
			Links:       r.postIdeaRepo,
			Dismissals:  r.dismissalRepo,
		},
		packDeps: packs.Deps{
			Ideas:     ideas.New(r.ideaRepo, r.userRepo),
			IdeaRepo:  r.ideaRepo,
			Titles:    r.entityTitleRepo,
			Compose:   compose.New(d.db, r.ideaRepo, r.campaignRepo, r.postIdeaRepo, r.postLogRepo, d.hub).WithSeries(r.seriesRepo),
			Hub:       d.hub,
			Assets:    r.pieceRepo,
			Files:     r.assetFileRepo,
			Campaigns: r.campaignRepo,
			Tags:      r.tagRepo,
			Chunks:    r.chunksRepo,
			Embedder:  d.ingest.embedder,
			Analysis:  d.analysis,
			Analyses:  r.assetAnalysisRepo,
			CreateCampaign: &create.Service{
				Campaigns: r.campaignRepo, Types: r.campaignTypeRepo, Limiter: d.entitlements.limiter,
				Analysis: d.analysis, Activity: d.activity.recorder,
			},
			CampaignTypes:     r.campaignTypeRepo,
			URLImport:         newURLImporter(d),
			Actions:           r.actionRepo,
			ProposalThreshold: d.cfg.AssistantProposalThreshold,
			DraftMax:          d.cfg.DraftPostMax,
			Posts:             r.postRepo,
			Remove:            postRemover{blobs: deleteAttachmentBlobs(d.store, r.postAttachmentRepo), withdraw: d.svc.withdraw, jobs: d.enqueuer},
			Attachments:       r.postAttachmentRepo,
			Links:             r.postIdeaRepo,
			Dismissals:        r.dismissalRepo,
			Calendar:          views,
			Analytics:         d.analytics.Service(),
			Brand:             r.brandRepo,
			Series:            d.svc.series,
			Distill:           d.brandDistill,
			Activity:          d.svc.activityReport,
			Settings:          r.settingRepo,
			SocialAccounts:    r.socialAccountRepo,
			ProfileID:         d.zernioProfileID,
			AutoPublish:       r.autoPublishAllowlistRepo,
			ConnectPlatform:   connectablePlatform,
			Digest:            weeklyDigest(d),
			Versions:          r.postVersionRepo,
			PostLogs:          r.postLogRepo,
			Users:             r.userRepo,
		},
		assistantRepos: assistant.Repos{
			Proposals:  r.proposalRepo,
			Messages:   r.assistantMessageRepo,
			Events:     d.hub,
			Views:      views,
			SavedViews: r.savedViewRepo,
			SavedViewLists: savedviews.New(r.savedViewRepo, d.hub,
				ideas.NewSurface(r.ideaRepo), assets.NewSurface(r.pieceRepo)),
		},
		draftPostRepos: draft_post.DraftPostRepos{
			Campaigns: r.campaignRepo,
			Platforms: r.platformRepo,
			Posts:     r.postRepo,
			Notes:     r.postNoteRepo,
			Brands:    r.brandRepo,
		},
		campaignOverviewSvc: d.svc.campaignOverview,
		cloneSvc:            d.svc.clone,
		threadSplitSvc:      d.svc.threadSplit,
		restoreSvc:          d.svc.restore,
		scheduleSvc:         d.svc.schedule,
		noteSvc:             d.svc.notes,
		postSets: postSets{
			adapt: d.svc.adapt, drift: d.svc.drift, pieceStats: d.analytics.Service(), profileID: d.zernioProfileID,
		},
		recorder:    d.usage.recorder,
		checker:     d.usage.checker,
		notifier:    d.notifier,
		limiter:     d.entitlements.limiter,
		qualityAuto: d.qualityAuto,
	}
}

// connectablePlatform names a platform the workspace can connect and publish
// to, by its Zernio slug.
func connectablePlatform(slug string) (string, bool) {
	p := pubzernio.LookupSupportedPlatform(slug)
	if p == nil {
		return "", false
	}
	return p.Label, true
}

// postLanguageRepo returns the language writer of the bun post repository,
// or nil for one that has none, which skips recording the language.
func postLanguageRepo(posts repository.PostRepository) repository.PostLanguageRepository {
	l, _ := posts.(repository.PostLanguageRepository)
	return l
}
