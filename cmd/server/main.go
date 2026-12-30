// @title           Content Control Center API
// @version         1.0
// @description     REST API for the Content Control Center application.
// @host            localhost:9001
// @BasePath        /
//
// @securityDefinitions.apikey  CookieAuth
// @in                          cookie
// @name                        c3_session
// @description                 Session token obtained from POST /api/sessions (login).
//
// @securityDefinitions.apikey  PluginToken
// @in                          header
// @name                        Authorization
// @description                 "Bearer ogp_…" plugin token collected through the plugin pairing flow.
package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/uptrace/bun"
	"google.golang.org/grpc"

	_ "github.com/ogen-app/ogen/docs"
	"github.com/ogen-app/ogen/src/infra/crypto/envelope"
	"github.com/ogen-app/ogen/src/infra/database"
	"github.com/ogen-app/ogen/src/infra/email/resend"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/sanity"
	"github.com/ogen-app/ogen/src/infra/secrets"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/jobs/outbox"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/config"
	"github.com/ogen-app/ogen/src/kernel/httptransport"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/memlimit"
	"github.com/ogen-app/ogen/src/kernel/telemetry"
	jobsclient "github.com/ogen-app/ogen/src/transport/grpc/client/jobs"
	grpcserver "github.com/ogen-app/ogen/src/transport/grpc/server"
	"github.com/ogen-app/ogen/src/transport/server"
	"github.com/ogen-app/ogen/src/usecase/feedback"
	"github.com/ogen-app/ogen/src/usecase/marketing"
	"github.com/ogen-app/ogen/src/usecase/notify"
	"github.com/ogen-app/ogen/src/usecase/receipts"
)

const (
	shutdownGrace   = 10 * time.Second
	backfillTimeout = 2 * time.Minute
)

func main() {
	cfg, err := config.Load()
	if err != nil {
		// The structured logger is built from cfg, so this error predates it.
		log.Fatalf("load config: %v", err)
	}
	logging.New(cfg)
	// Before telemetry.Init and the Genkit runtime wrap the default transport.
	httptransport.TuneDefault()
	if limit := memlimit.Apply(); limit > 0 {
		slog.Info("go memory limit set from cgroup", logging.AttrComponent, "boot", "limit_bytes", limit)
	}

	if err := run(cfg); err != nil {
		slog.Error("server exited", logging.AttrComponent, "boot", logging.AttrError, err)
		os.Exit(1)
	}
}

// run boots and serves until a termination signal or a listener failure. It
// returns rather than exiting so every deferred cleanup (telemetry flush, pool
// close, gRPC drain) runs on both paths.
func run(cfg *config.Config) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Must precede anything that creates OTel spans (DB pool, gRPC, Genkit).
	// Init failure is fail-open: telemetry never blocks boot.
	telemetryShutdown, err := telemetry.Init(ctx, cfg)
	if err != nil {
		slog.Warn("telemetry init failed, disabling (fail-open)",
			logging.AttrComponent, "boot", logging.AttrError, err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := telemetryShutdown(flushCtx); err != nil {
			slog.Warn("telemetry shutdown", logging.AttrComponent, "boot", logging.AttrError, err)
		}
	}()

	db, err := database.New(cfg.DSN, cfg.Debug)
	if err != nil {
		return fmt.Errorf("connect to database: %w", err)
	}
	db.SetMaxOpenConns(cfg.DBMaxOpenConns)
	db.SetMaxIdleConns(cfg.DBMaxIdleConns)
	defer func() { _ = db.Close() }()

	if err := database.Migrate(ctx, db); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	// Retiring River can't be undone: hand its jobs over only to a pipeline
	// that will run them, or the boot fails with River already gone.
	if err := server.RequireJobPipeline(ctx, cfg); err != nil {
		return err
	}
	if moved, err := queues.RetireRiver(ctx, db.DB); err != nil {
		return err
	} else if moved > 0 {
		slog.InfoContext(ctx, "moved River's unfinished jobs to river-service", logging.AttrComponent, "boot", "jobs", moved)
	}

	analyticsDB := openAnalytics(ctx, cfg)
	if analyticsDB != nil {
		defer func() { _ = analyticsDB.Close() }()
	}

	store, cipher, err := initSecrets(ctx, cfg, db)
	if err != nil {
		return err
	}

	// Shared by the HTTP server and the internal gRPC server, so an operator
	// tier change over gRPC reaches the tenant's open tabs. The per-user cap
	// counts both SSE streams across every tab; 30 keeps evict-oldest off the
	// normal path while still bounding runaway clients.
	hub := eventhub.New(eventhub.Config{MaxSubscribersPerUser: 30})

	// Detached from the signal: server.New starts the outbox relay and refresh
	// loops with this ctx; the app's shutdown hooks stop them instead.
	app, err := server.New(context.WithoutCancel(ctx), db, analyticsDB, cfg, store, cipher, hub)
	if err != nil {
		return fmt.Errorf("init server: %w", err)
	}

	if gs := startInternalGRPC(cfg, db, analyticsDB, store, hub); gs != nil {
		defer stopGRPC(gs, shutdownGrace)
	}

	// bootedAt bounds the activity backfill to post_logs that predate this
	// process, so it can never duplicate events the live path writes.
	go runBootBackfills(ctx, db, analyticsDB, time.Now())

	slog.Info("server listening", logging.AttrComponent, "boot", "addr", cfg.Addr)
	serveErr := make(chan error, 1)
	go func() { serveErr <- app.Listen(cfg.Addr) }()

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		stop() // restore default signal handling so a second signal force-quits
		slog.Info("shutdown signal received; draining", logging.AttrComponent, "boot")
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if err := app.ShutdownWithContext(shutCtx); err != nil {
			slog.Error("graceful shutdown failed", logging.AttrComponent, "boot", logging.AttrError, err)
		}
		return nil
	}
}

// openAnalytics connects and migrates the isolated TimescaleDB pool. Usage and
// activity analytics are fail-open: any failure logs and returns nil, and the
// API runs with analytics disabled.
func openAnalytics(ctx context.Context, cfg *config.Config) *bun.DB {
	if cfg.AnalyticsDSN == "" {
		return nil
	}
	adb, err := database.NewAnalytics(cfg.AnalyticsDSN, cfg.Debug)
	if err != nil {
		slog.Warn("usage analytics connect failed, disabling (fail-open)",
			logging.AttrComponent, "boot", logging.AttrError, err)
		return nil
	}
	if err := database.MigrateAnalytics(ctx, adb); err != nil {
		slog.Warn("usage analytics migrate failed, disabling (fail-open)",
			logging.AttrComponent, "boot", logging.AttrError, err)
		_ = adb.Close()
		return nil
	}
	return adb
}

// initSecrets builds the envelope-encrypted secret store and seeds it from the
// environment on first boot. It also returns the KEK cipher, which the API
// server reuses to seal Zernio connect tokens at rest. A KEK error is fatal:
// running without an unwrapper would make rotated keys silently unrecoverable.
func initSecrets(ctx context.Context, cfg *config.Config, db *bun.DB) (secrets.Store, *envelope.Cipher, error) {
	cipher, kekSrc, err := secrets.InitCipher(cfg.KEKPath)
	if err != nil {
		return nil, nil, fmt.Errorf("init secret cipher: %w", err)
	}
	store := secrets.NewStore(repository.NewSecretRepository(db), cipher)

	// First-boot seeds only; afterwards secrets are set and rotated over the
	// gRPC secrets service. Empty values are fine: each feature degrades off.
	bootResult, err := secrets.MigrateFromEnv(ctx, store, []secrets.EnvSource{
		{Name: secrets.NameAnthropicAPIKey, EnvValue: cfg.AnthropicAPIKey},
		{Name: secrets.NameZernioAPIKey, EnvValue: cfg.ZernioAPIKey},
		{Name: secrets.NameGeminiAPIKey, EnvValue: os.Getenv("GEMINI_API_KEY")},
		{Name: secrets.NameResendAPIKey, EnvValue: cfg.ResendAPIKey},
		{Name: secrets.NameResendWebhookSecret, EnvValue: cfg.ResendWebhookSecret},
		{Name: secrets.NameEmailLinkSecret, EnvValue: cfg.EmailLinkSecret},
		{Name: secrets.NameFirecrawlAPIKey, EnvValue: cfg.FirecrawlAPIKey},
		{Name: secrets.NamePolarAccessToken, EnvValue: cfg.PolarAccessToken},
		// The webhook secret seeds the mode billing runs in.
		{Name: secrets.PolarWebhookSecretName(cfg.BillingTestMode), EnvValue: cfg.PolarWebhookSecret},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("migrate secrets from env: %w", err)
	}
	// The unsubscribe-link HMAC key has no operator source; generate a stable
	// one on first boot so one-click unsubscribe works out of the box.
	if err := secrets.EnsureGenerated(ctx, store, secrets.NameEmailLinkSecret); err != nil {
		return nil, nil, fmt.Errorf("ensure email link secret: %w", err)
	}
	secrets.LogBootSummary(kekSrc, filepath.Join(cfg.KEKPath, secrets.KEKFilename), bootResult)
	return store, cipher, nil
}

// marketingAdmin builds Harbor's marketing surface: the audience and the
// broadcasts. Import confirmations, broadcast dispatches and test sends go
// through the job outbox like the other admin emails. Previews render with
// the send path's renderer and link signing. Without object storage or
// EMAIL_ASSETS_PUBLIC_URL, image uploads are off; without river-service, a
// cancel leaves a delivered dispatch to find its broadcast cancelled.
func marketingAdmin(cfg *config.Config, db *bun.DB, store secrets.Store, enqueuer *queues.Enqueuer) *grpcserver.MarketingAdmin {
	topics := repository.NewEmailTopicRepository(db)
	contacts := repository.NewEmailContactRepository(db)
	audiences := repository.NewEmailAudienceRepository(db)
	suppressions := repository.NewEmailSuppressionRepository(db)
	broadcastRepo := repository.NewEmailBroadcastRepository(db)
	broadcastReport := repository.NewEmailBroadcastReportRepository(db)
	mail := queues.EmailDeps{
		Contacts: contacts, Topics: topics, Broadcasts: broadcastRepo,
		From: cfg.EmailFrom, ReplyTo: cfg.EmailReplyTo, MarketingFrom: cfg.MarketingFrom, PostalAddress: cfg.MarketingPostalAddress,
		AppBaseURL: cfg.AppBaseURL, LinkBaseURL: cmp.Or(cfg.EmailLinkBaseURL, cfg.AppBaseURL),
		LinkSecret: func(ctx context.Context) (string, error) { return store.Get(ctx, secrets.NameEmailLinkSecret) },
	}
	riverJobs, err := jobsclient.New(jobsclient.Config{Addr: cfg.RiverServiceAddr, Token: cfg.RiverServiceAuthToken})
	if err != nil {
		slog.Error("marketing admin: river-service client init failed; cancels only withdraw undelivered dispatches", logging.AttrComponent, "boot", logging.AttrError, err)
	}
	var canceller marketing.JobCanceller
	if riverJobs != nil {
		canceller = riverJobs
	}
	objects, err := storage.New(cfg)
	if err != nil {
		slog.Error("marketing admin: storage init failed; email image uploads disabled", logging.AttrComponent, "boot", logging.AttrError, err)
	}
	var images marketing.ImageStore
	if objects != nil {
		images = objects
	}
	return &grpcserver.MarketingAdmin{
		Broadcasts: marketing.NewBroadcasts(marketing.BroadcastsDeps{
			Repo: broadcastRepo, Report: broadcastReport, Contacts: contacts, Topics: topics, Audiences: audiences,
			Mail: mail, Jobs: enqueuer, Cancel: canceller, Releases: sanity.New(""),
		}),
		BroadcastRepo:   broadcastRepo,
		BroadcastReport: broadcastReport,
		Library:         marketing.NewLibrary(repository.NewEmailLibraryRepository(db), broadcastRepo, images, cfg.EmailAssetsPublicURL),
		Topics:          topics,
		Contacts:        contacts,
		Audiences:       audiences,
		Suppressions:    suppressions,
		Logs:            repository.NewEmailLogRepository(db),
		Groups:          repository.NewTenantGroupRepository(db),
		Weekly:          repository.NewWeeklyReportRepository(db),
		Prefs:           marketing.New(db, topics, contacts, suppressions),
		Importer:        marketing.NewImporter(db, topics, contacts, suppressions, audiences, enqueuer),
		Journeys:        server.NewJourneys(db, enqueuer),
		JourneyRepo:     repository.NewEmailJourneyRepository(db),
	}
}

// startInternalGRPC starts the operator gRPC surface used by Harbor. It runs
// only when both an address and an auth token are configured, and any failure
// is logged and non-fatal so the primary HTTP surface still comes up. It
// returns the running server, or nil when it is disabled or failed to start.
// feedbackAdmin is what FeedbackAdminService reads and writes with. Without
// object storage, attachment URLs are left out; without the analytics DB,
// admin changes aren't added to the workspaces' activity feeds.
func feedbackAdmin(cfg *config.Config, db, analyticsDB *bun.DB, hub eventhub.Hub, emails feedback.Emailer) grpcserver.FeedbackAdmin {
	objects, err := storage.New(cfg)
	if err != nil {
		slog.Error("feedback admin: storage init failed; attachment urls disabled", logging.AttrComponent, "boot", logging.AttrError, err)
	}
	repo := repository.NewFeedbackAdminRepository(db)
	var activity feedback.ActivityWriter
	if analyticsDB != nil {
		activity = repository.NewActivityRepository(analyticsDB)
	}
	notifier := notify.New(repository.NewNotificationRepository(db), hub)
	return grpcserver.FeedbackAdmin{
		Repo:       repo,
		Storage:    objects,
		PublicRead: cfg.StoragePublicRead,
		Admin:      feedback.NewAdmin(repo, repository.NewFeedbackRepository(db), notifier, emails, activity, cfg.AppBaseURL),
	}
}

func startInternalGRPC(cfg *config.Config, db, analyticsDB *bun.DB, store secrets.Store, hub eventhub.Hub) *grpc.Server {
	if cfg.GRPCAddr == "" || cfg.GRPCAuthToken == "" {
		return nil
	}

	// Registration notifications go through the job outbox; the app's relay
	// delivers them to river-service.
	adminEmailEnqueuer := queues.NewEnqueuer(outbox.NewWriter(db.DB))

	// Harbor's billing surface. A billing misconfiguration already failed the
	// HTTP app's boot, so an error here only disables these RPCs.
	var billingAdmin grpcserver.BillingAdmin
	svc, err := server.NewBillingService(server.BillingRuntime{
		Config: cfg, DB: db, Secrets: store, Hub: hub, Jobs: adminEmailEnqueuer,
		Notifier: notify.New(repository.NewNotificationRepository(db), hub),
	})
	if err != nil {
		slog.Error("grpc billing admin init failed; billing RPCs disabled (non-fatal)", logging.AttrComponent, "boot", logging.AttrError, err)
	} else {
		billingAdmin = svc
	}

	// Per-call key resolution, so a rotated Resend key applies without a reboot.
	resendClient := resend.New(func(ctx context.Context) (string, error) { return store.Get(ctx, secrets.NameResendAPIKey) }, cfg.EmailBaseURL, cfg.EmailHTTPTimeout)

	// Harbor's receipt extraction. Without it ProcessReceipt answers
	// Unimplemented; the rest of the surface is unaffected.
	var receiptSvc grpcserver.ReceiptProcessor
	if extractor, err := server.NewReceiptExtractor(context.Background(), store); err != nil {
		slog.Error("receipt extraction init failed; ProcessReceipt disabled (non-fatal)", logging.AttrComponent, "boot", logging.AttrError, err)
	} else {
		receiptSvc = &receipts.Service{Fetcher: resendClient, Extractor: extractor}
	}

	gs, err := grpcserver.New(grpcserver.Deps{
		Token:              cfg.GRPCAuthToken,
		Secrets:            store,
		Tiers:              repository.NewTenantTierRepository(db),
		Groups:             repository.NewTenantGroupRepository(db),
		Tenants:            repository.NewTenantRepository(db),
		TierVersions:       repository.NewTenantTierVersionRepository(db),
		TierAssignments:    repository.NewTenantTierAssignmentRepository(db),
		Platforms:          repository.NewPlatformRepository(db),
		PlatformLimits:     repository.NewPlatformGlobalLimitsRepository(db),
		FlowModelConfigs:   repository.NewFlowModelConfigRepository(db),
		EmailLogs:          repository.NewEmailLogRepository(db),
		EmailEvents:        repository.NewEmailEventRepository(db),
		EmailBodies:        repository.NewEmailBodyRepository(db),
		LiveEmailBodies:    resendClient,
		Users:              repository.NewUserRepository(db),
		AdminEmailEnqueuer: adminEmailEnqueuer,
		HarborBaseURL:      cfg.HarborBaseURL,
		Announcements:      repository.NewAnnouncementRepository(db),
		Marketing:          marketingAdmin(cfg, db, store, adminEmailEnqueuer),
		Feedback:           feedbackAdmin(cfg, db, analyticsDB, hub, adminEmailEnqueuer),
		Billing:            billingAdmin,
		TenantInvites:      server.NewSignupAccessService(db, cfg, adminEmailEnqueuer),
		Receipts:           receiptSvc,
		AnthropicCosts:     server.NewAnthropicCosts(store),
		Hub:                hub,
	})
	if err != nil {
		slog.Error("grpc init failed; internal grpc disabled (non-fatal)", logging.AttrComponent, "boot", logging.AttrError, err)
		return nil
	}

	lis, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		slog.Error("grpc listen failed; internal grpc disabled (non-fatal)", logging.AttrComponent, "boot", logging.AttrError, err)
		return nil
	}
	slog.Info("internal grpc listening", logging.AttrComponent, "boot", "addr", cfg.GRPCAddr)
	// A containerised deploy almost never wants loopback: other services on the
	// private network could never connect.
	if grpcAddrIsLoopback(cfg.GRPCAddr) {
		slog.Warn("internal grpc bound to loopback; unreachable from other containers/hosts — set GRPC_ADDR=:9091 to reach it over a private network (e.g. Railway)",
			logging.AttrComponent, "boot", "addr", cfg.GRPCAddr)
	}
	go func() {
		if err := gs.Serve(lis); err != nil {
			slog.Error("internal grpc exited", logging.AttrComponent, "boot", logging.AttrError, err)
		}
	}()
	return gs
}

// stopGRPC drains in-flight RPCs, falling back to a hard stop after grace so a
// long-lived stream can't hold shutdown open.
func stopGRPC(gs *grpc.Server, grace time.Duration) {
	done := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		gs.Stop()
	}
}

// runBootBackfills runs the idempotent, restart-safe boot backfills off the
// critical path so the listeners come up right after migrations. Each gets its
// own bounded context derived from ctx, so shutdown cancels them.
func runBootBackfills(ctx context.Context, db, analyticsDB *bun.DB, bootedAt time.Time) {
	if analyticsDB != nil {
		func() {
			ctx, cancel := context.WithTimeout(ctx, backfillTimeout)
			defer cancel()
			if n, err := repository.BackfillPostLogsToActivity(ctx, db, analyticsDB, bootedAt); err != nil {
				slog.Warn("post_logs → tenant_activity_events backfill failed (non-fatal)",
					logging.AttrComponent, "boot", logging.AttrError, err)
			} else if n > 0 {
				slog.Info("post_logs migrated to tenant_activity_events",
					logging.AttrComponent, "boot", "rows", n)
			}
		}()
	}

	// The entitlement resolver falls back to tier_id, so a skipped run only
	// delays the explicit assignment history rows.
	ctx, cancel := context.WithTimeout(ctx, backfillTimeout)
	defer cancel()
	if rep, err := repository.BackfillTenantTierAssignments(ctx, db, false); err != nil {
		slog.Warn("tenant tier-assignment backfill failed (non-fatal)",
			logging.AttrComponent, "boot", logging.AttrError, err)
	} else if rep.Assigned > 0 || rep.SkippedNoVersion > 0 {
		slog.Info("tenant tier-assignment backfill",
			logging.AttrComponent, "boot",
			"assigned", rep.Assigned, "skipped_no_version", rep.SkippedNoVersion, "candidates", rep.Candidates)
	}
}

// grpcAddrIsLoopback reports whether addr binds only a loopback interface. A
// wildcard bind (":9091") and unparseable or hostname addresses report false,
// so the warning is never spurious.
func grpcAddrIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
