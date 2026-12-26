package handlers

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/crypto/envelope"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/jobs"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/connectlink"
	"github.com/ogen-app/ogen/src/usecase/pinterestboards"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
)

// fastPollWindow is the fast-cadence window the worker honours after a
// connect link is issued. Per the ticket: 10 minutes.
const fastPollWindow = 10 * time.Minute

// connectSessionTTL bounds a headless connect session's lifetime and
// is the expiry advertised as connectLinkResponse.ExpiresAt. It matches Zernio's
// 15-minute connect_token expiry: the whole connect flow (open link → authorize
// → any in-Ogen pick) must complete within it, since the session row is not
// extended on the awaiting_selection transition. A callback or pick arriving
// later finds the session gone and fails closed.
const connectSessionTTL = 15 * time.Minute

// ZernioHandler exposes the integration endpoints under
// /api/integrations/zernio.
type ZernioHandler struct {
	integ        *zernio.Integration
	bootstrapper *zernio.Bootstrapper
	settings     zernio.SettingsStore
	platforms    repository.PlatformRepository
	accounts     repository.SocialAccountRepository
	posts        repository.PostRepository
	worker       *zernio.Worker
	rateLimiter  *zernio.RateLimiter
	auth         fiber.Handler

	// Headless connect flow. connectSessions holds the short-lived
	// per-connect state; cipher seals the Zernio connect_token/tempToken at
	// rest; appBaseURL builds the absolute backend callback + SPA landing URLs.
	connectSessions repository.ZernioConnectSessionRepository
	cipher          *envelope.Cipher
	appBaseURL      string

	// limiter caps connected accounts (connected_accounts) before a connect
	// link is issued; nil skips the check.
	limiter *entitlements.Limiter

	// access limits connects to the platforms the workspace may use;
	// telegramChats and telegramBot back the Telegram connect endpoints.
	access        *platformaccess.Checker
	telegramChats telegramChats
	telegramCodes repository.TelegramCodeSessionRepository
	telegramBot   string

	// avatars mints the accounts' picture links; the zero value mints none.
	avatars avatarLinks

	// boards serves the Pinterest board endpoints; nil turns them off.
	boards *pinterestboards.Service

	// invites serves the connect-link endpoints; nil turns them off.
	invites *connectInvites

	// healthChecks queues a health check of the workspace's accounts after a
	// connect; nil leaves a reconnected account's health to the next sweep.
	healthChecks ConnectionHealthChecks
}

// ConnectionHealthChecks queues a health check of a tenant's accounts;
// *queues.Enqueuer implements it.
type ConnectionHealthChecks interface {
	EnqueueConnectionHealthCheck(ctx context.Context, tenantID, profileID string, at time.Time) error
}

// WithHealthChecks checks the workspace's account health shortly after every
// connect, so a reconnected account stops showing its old connection stage
// before the next sweep.
func (h *ZernioHandler) WithHealthChecks(c ConnectionHealthChecks) *ZernioHandler {
	h.healthChecks = c
	return h
}

// WithLimiter enforces the connected_accounts entitlement on connect links.
func (h *ZernioHandler) WithLimiter(l *entitlements.Limiter) *ZernioHandler {
	h.limiter = l
	return h
}

// WithAvatarLinks makes the accounts' avatarUrl link to the stored copies of
// their pictures; without it avatarUrl is empty.
func (h *ZernioHandler) WithAvatarLinks(store storage.Storage, publicRead bool) *ZernioHandler {
	h.avatars = avatarLinks{store: store, publicRead: publicRead}
	return h
}

func NewZernioHandler(
	integ *zernio.Integration,
	bootstrapper *zernio.Bootstrapper,
	settings zernio.SettingsStore,
	platforms repository.PlatformRepository,
	accounts repository.SocialAccountRepository,
	posts repository.PostRepository,
	worker *zernio.Worker,
	rateLimiter *zernio.RateLimiter,
	auth fiber.Handler,
	connectSessions repository.ZernioConnectSessionRepository,
	cipher *envelope.Cipher,
	appBaseURL string,
) *ZernioHandler {
	return &ZernioHandler{
		integ:           integ,
		bootstrapper:    bootstrapper,
		settings:        settings,
		platforms:       platforms,
		accounts:        accounts,
		posts:           posts,
		worker:          worker,
		rateLimiter:     rateLimiter,
		auth:            auth,
		connectSessions: connectSessions,
		cipher:          cipher,
		appBaseURL:      appBaseURL,
	}
}

func (h *ZernioHandler) Register(app *fiber.App) {
	// Health is intentionally unauthenticated, matching /api/health —
	// monitoring agents need to scrape it without holding a session.
	app.Get("/api/integrations/zernio/health", h.Health)

	// The headless OAuth callback is a browser redirect target from
	// Zernio, so it sits OUTSIDE the cookie-auth group — the session cookie may
	// not survive the cross-site redirect. It authenticates via the unguessable
	// connect-session id (ogen_cn) instead.
	app.Get("/api/integrations/zernio/connect/callback", h.ConnectCallback)
	// A connect link's recipient has no Ogen login; the link's token is the
	// capability.
	h.registerPublicConnectInvites(app)

	g := app.Group("/api/integrations/zernio", h.auth)
	g.Get("/platforms", h.ListPlatforms)
	g.Post("/connect-links", h.CreateConnectLink)
	// In-Ogen picker for multi-target connects (LinkedIn orgs, FB pages).
	g.Get("/connect/pending/:id", h.GetPendingConnection)
	g.Post("/connect/pending/:id/select", h.SelectPendingConnection)
	h.registerTelegram(g)
	g.Get("/accounts", h.ListAccounts)
	g.Delete("/accounts/:id", h.DisconnectAccount)
	h.registerBoards(g)
	h.registerConnectInvites(g)
	g.Post("/sync", h.TriggerSync)
	g.Post("/profile/repair", h.RepairProfile)
}

type healthResponse struct {
	Enabled        bool   `json:"enabled"`
	State          string `json:"state"`
	ProfileID      string `json:"profileId,omitempty"`
	LastSyncAt     string `json:"lastSyncAt,omitempty"`
	LastSyncStatus string `json:"lastSyncStatus,omitempty"`
	// AccountCount is per-tenant, so it is a pointer that stays nil (and is
	// omitted) on the unauthenticated/tenantless path — a bare "accountCount":0
	// there would falsely read as "this tenant has 0 accounts". It is set only
	// inside the tenant-scoped branch below, after ListActive.
	AccountCount *int `json:"accountCount,omitempty"`
}

// Health godoc
// @Summary      Zernio integration health
// @Description  Public endpoint suitable for inclusion in monitoring
// @Description  dashboards. Reports the app-wide enabled flag and state
// @Description  (disabled / degraded / ok). Per-tenant profile and sync
// @Description  detail is included only when the caller carries a tenant.
// @Tags         zernio
// @Produce      json
// @Success      200  {object}  healthResponse
// @Router       /api/integrations/zernio/health [get]
func (h *ZernioHandler) Health(c *fiber.Ctx) error {
	resp := healthResponse{
		Enabled: h.integ.Enabled(),
		State:   string(h.integ.State()),
	}
	// enabled/state are app-wide — they reflect the shared zernio_api_key, not
	// any tenant. The profile, last-sync, and account count are per-tenant,
	// so only include them when the caller carries a tenant. This
	// endpoint is unauthenticated, so it must not run a tenant-scoped query
	// without one (it would fail closed with ErrNoTenant).
	if _, ok := tenantctx.From(reqCtx(c)); ok {
		profileID, _, err := h.settings.Get(reqCtx(c), zernio.SettingProfileID)
		if err != nil {
			return err
		}
		resp.ProfileID = profileID
		if profileID != "" {
			rows, err := h.accounts.ListActive(reqCtx(c), profileID)
			if err != nil {
				return err
			}
			count := len(rows)
			resp.AccountCount = &count
		}
		// Surface real store I/O failures instead of masking them as empty
		// metadata (consistent with the profileID read above). A missing row
		// (found=false, err=nil) legitimately yields "" and is omitted.
		lastAt, _, err := h.settings.Get(reqCtx(c), zernio.SettingLastSyncAt)
		if err != nil {
			return err
		}
		lastStatus, _, err := h.settings.Get(reqCtx(c), zernio.SettingLastSyncStatus)
		if err != nil {
			return err
		}
		resp.LastSyncAt = lastAt
		resp.LastSyncStatus = lastStatus
	}
	return c.JSON(resp)
}

// platformInfo is the GET /platforms entry shape.
type platformInfo struct {
	ID                 string   `json:"id"`
	Label              string   `json:"label"`
	SupportedPostTypes []string `json:"supportedPostTypes"`
}

type platformsResponse struct {
	Platforms []platformInfo `json:"platforms"`
}

// ListPlatforms godoc
// @Summary      List Zernio-supported platforms (Phase 1 allowlist)
// @Description  Deprecated: prefer GET /api/platforms, which surfaces the
// @Description  same publisher information (and connection state) inline
// @Description  per platform. This endpoint stays for clients that
// @Description  haven't migrated yet and will be removed in a later
// @Description  cycle.
// @Description
// @Description  Returns the Phase 1 allowlist with each platform's
// @Description  supportedPostTypes derived from the local platforms
// @Description  table.
// @Tags         zernio
// @Deprecated
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  platformsResponse
// @Failure      401  {object}  map[string]string
// @Router       /api/integrations/zernio/platforms [get]
func (h *ZernioHandler) ListPlatforms(c *fiber.Ctx) error {
	allowlist := zernio.SupportedPlatforms()
	out := make([]platformInfo, 0, len(allowlist))
	for _, p := range allowlist {
		platform, err := h.platforms.GetByID(reqCtx(c), p.OgenID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// A missing local platforms row is treated as "no post types known"
		// rather than a failure — the allowlist is the source of truth for
		// what Zernio supports; the post-types map is best-effort metadata.
		var postTypes []string
		if platform != nil {
			postTypes = make([]string, 0, len(platform.PostTypes))
			for slug := range platform.PostTypes {
				postTypes = append(postTypes, slug)
			}
		}
		out = append(out, platformInfo{
			ID:                 p.ZernioID,
			Label:              p.Label,
			SupportedPostTypes: postTypes,
		})
	}
	return c.JSON(platformsResponse{Platforms: out})
}

type connectLinkRequest struct {
	Platform string `json:"platform" validate:"required"`
	// ReturnTo is where the browser comes back to after the platform's
	// consent: "" (Settings) or "onboarding" (setup after signup).
	ReturnTo string `json:"returnTo" enums:",onboarding"`
}

type connectLinkResponse struct {
	Platform   string    `json:"platform"`
	ConnectURL string    `json:"connectUrl"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// CreateConnectLink godoc
// @Summary      Create a Zernio connect link
// @Description  Returns a one-shot connect URL that the user opens in
// @Description  a browser to authorize a social account on the chosen
// @Description  platform. The URL contains a short-lived token.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body      connectLinkRequest  true  "Platform to connect"
// @Success      200   {object}  connectLinkResponse
// @Failure      400   {object}  map[string]string  "invalid_platform or invalid_return_to"
// @Failure      401   {object}  map[string]string
// @Failure      409   {object}  map[string]string  "integration_disabled"
// @Failure      429   {object}  map[string]string  "rate_limited"
// @Failure      503   {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/connect-links [post]
func (h *ZernioHandler) CreateConnectLink(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}

	var req connectLinkRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	if zernio.LookupSupportedPlatform(req.Platform) == nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	if err := h.linkConnectable(reqCtx(c), req.Platform); err != nil {
		return err
	}
	if !models.ValidZernioConnectReturn(req.ReturnTo) {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_return_to")
	}

	// The plan's connected-accounts cap is checked before anything is
	// provisioned: an account over it would never be usable.
	var hold quotaHold
	if h.limiter != nil {
		var err error
		if hold, err = requireQuotaAmount(c, h.limiter, "connected_accounts", 1); err != nil {
			return err
		}
	}

	if allow, retryAfter := h.rateLimiter.Allow(); !allow {
		seconds := max(int(math.Ceil(retryAfter.Seconds())), 1)
		c.Set("Retry-After", strconv.Itoa(seconds))
		return fiber.NewError(fiber.StatusTooManyRequests, "rate_limited")
	}

	svc := &connectlink.Service{
		Integration:    h.integ,
		Bootstrapper:   h.bootstrapper,
		Settings:       h.settings,
		Sessions:       h.connectSessions,
		CallbackURL:    h.connectCallbackURL,
		NewSessionID:   newConnectSessionID,
		SessionTTL:     connectSessionTTL,
		FastPollWindow: fastPollWindow,
	}
	link, err := svc.Create(reqCtx(c), connectlink.Request{Platform: req.Platform, ReturnTo: req.ReturnTo})
	if err != nil {
		return connectLinkError(err)
	}

	// Log the redacted URL only — the query string carries a short-lived token.
	slog.InfoContext(reqCtx(c), "connect link issued", logging.AttrComponent, "zernio", "platform", req.Platform, "profile", link.ProfileID, "url", redactConnectURL(link.URL))
	hold.dispatch(reqCtx(c))

	return c.JSON(connectLinkResponse{
		Platform:   req.Platform,
		ConnectURL: link.URL,
		ExpiresAt:  link.ExpiresAt,
	})
}

// linkConnectable checks the workspace may use the platform and that it
// connects through a sign-in link: Telegram has its own endpoints.
func (h *ZernioHandler) linkConnectable(ctx context.Context, platform string) error {
	p, err := h.platforms.GetByZernioID(ctx, platform)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	if p.ConnectMode == models.ConnectModeTelegramBot {
		return fiber.NewError(fiber.StatusUnprocessableEntity, "connect_mode_unsupported")
	}
	ok, err := h.access.Visible(ctx, p)
	if err != nil {
		return err
	}
	if !ok {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	return nil
}

// connectLinkError maps a connect-link use-case error onto its response.
func connectLinkError(err error) error {
	switch {
	case errors.Is(err, connectlink.ErrDegraded):
		return fiber.NewError(fiber.StatusServiceUnavailable, err.Error())
	case errors.Is(err, connectlink.ErrNoTenant):
		return fiber.NewError(fiber.StatusUnauthorized, err.Error())
	}
	if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
		return fiber.NewError(http.StatusBadGateway, apiErr.Error())
	}
	return err
}

type accountsResponse struct {
	Accounts       []accountInfo `json:"accounts"`
	LastSyncAt     string        `json:"lastSyncAt,omitempty"`
	LastSyncStatus string        `json:"lastSyncStatus,omitempty"`
}

type accountInfo struct {
	ID           string    `json:"id"`
	Platform     string    `json:"platform"`
	Username     string    `json:"username"`
	DisplayName  string    `json:"displayName"`
	AvatarURL    string    `json:"avatarUrl"`
	IsActive     bool      `json:"isActive"`
	ConnectedAt  time.Time `json:"connectedAt"`
	LastSyncedAt time.Time `json:"lastSyncedAt"`
	// ChatType is a Telegram account's chat: channel, group or supergroup.
	ChatType string `json:"chatType,omitempty"`
	// PublishIssue says why posts to the account fail
	// (telegram_bot_not_admin); absent while publishing works.
	PublishIssue string `json:"publishIssue,omitempty"`
	// ConnectedVia is the connect link the account was connected through,
	// with who it was sent to. Shown to owners only (members can't see
	// links); null otherwise.
	ConnectedVia *connectedViaView `json:"connectedVia"`

	Settings accountSettingsResponse `json:"settings"`
}

// ListAccounts godoc
// @Summary      List Zernio social accounts (local mirror)
// @Description  Returns the local view of accounts attached via the
// @Description  Zernio profile, plus the last sync timestamp + status.
// @Description  Reads from the database — does not call Zernio.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Success      200  {object}  accountsResponse
// @Failure      401  {object}  map[string]string
// @Failure      409  {object}  map[string]string  "integration_disabled"
// @Router       /api/integrations/zernio/accounts [get]
func (h *ZernioHandler) ListAccounts(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	profileID, _, err := h.settings.Get(reqCtx(c), zernio.SettingProfileID)
	if err != nil {
		return err
	}
	// Never nil: a workspace with no Zernio profile yet reads `"accounts": []`.
	rows := []accountInfo{}
	if profileID != "" {
		fetched, err := h.accounts.ListActive(reqCtx(c), profileID)
		if err != nil {
			return err
		}
		via, err := h.connectedVia(c, fetched)
		if err != nil {
			return err
		}
		rows = make([]accountInfo, 0, len(fetched))
		for _, a := range fetched {
			rows = append(rows, accountInfo{
				ID:           a.ID,
				Platform:     a.Platform,
				Username:     a.Username,
				DisplayName:  a.DisplayName,
				AvatarURL:    h.avatars.url(reqCtx(c), a.AvatarKey),
				IsActive:     a.IsActive,
				ConnectedAt:  a.ConnectedAt,
				LastSyncedAt: a.LastSyncedAt,
				ChatType:     a.ChatType,
				PublishIssue: a.PublishIssue,
				ConnectedVia: via[a.ConnectedViaInviteID],
				Settings:     settingsResponse(a.Settings),
			})
		}
	}
	lastAt, _, _ := h.settings.Get(reqCtx(c), zernio.SettingLastSyncAt)
	lastStatus, _, _ := h.settings.Get(reqCtx(c), zernio.SettingLastSyncStatus)
	return c.JSON(accountsResponse{
		Accounts:       rows,
		LastSyncAt:     lastAt,
		LastSyncStatus: lastStatus,
	})
}

// DisconnectAccount godoc
// @Summary      Disconnect a Zernio social account from the tenant
// @Description  Removes a connected social account: deletes it upstream on
// @Description  Zernio (DELETE /accounts/{id}), then soft-deletes the local
// @Description  mirror row so a later sync doesn't revive it. Blocked with 409
// @Description  when the account still has scheduled posts, unless force=true.
// @Description  Idempotent: an unknown or already-disconnected id returns 404.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id     path   string  true   "Social account id"
// @Param        force  query  boolean false  "Disconnect even if scheduled posts reference the account"
// @Success      204  "Disconnected"
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "account_not_found"
// @Failure      409  {object}  map[string]string  "integration_disabled | account_has_scheduled_posts"
// @Failure      502  {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/accounts/{id} [delete]
func (h *ZernioHandler) DisconnectAccount(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}

	id := c.Params("id")
	if id == "" {
		return fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}
	force := c.QueryBool("force", false)

	profileID, _, err := h.settings.Get(reqCtx(c), zernio.SettingProfileID)
	if err != nil {
		return err
	}
	if profileID == "" {
		// No profile → this tenant has never connected anything to disconnect.
		return fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}

	account, err := h.accounts.GetActive(reqCtx(c), profileID, id)
	if err != nil {
		return notFound(err, "account_not_found")
	}

	// Refuse to strand scheduled posts unless the caller forces it.
	if !force {
		pending, err := h.posts.CountPendingByAccount(reqCtx(c), id)
		if err != nil {
			return err
		}
		if pending > 0 {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{
				"error":          "account_has_scheduled_posts",
				"scheduledPosts": pending,
			})
		}
	}

	// Remove upstream first so the local soft-delete sticks: the reconciler
	// revives any soft-deleted row Zernio still returns (reconcile.go), so a
	// local-only delete would bounce back on the next sync. A 404 upstream means
	// the account is already gone there — treat it as an idempotent no-op and
	// proceed to heal local state. Any other upstream failure stops here (no
	// local write) so Ogen and Zernio can't diverge.
	if err := h.integ.Client.DeleteAccount(reqCtx(c), id); err != nil {
		if !zernio.IsStatus(err, http.StatusNotFound) {
			jobs.ZernioAccountDisconnectFailed.Add(1)
			slog.ErrorContext(reqCtx(c), "zernio account delete failed",
				logging.AttrComponent, "zernio",
				"account_id", id,
				"platform", account.Platform,
				logging.AttrError, err)
			return fiber.NewError(http.StatusBadGateway, "integration_degraded")
		}
		slog.InfoContext(reqCtx(c), "zernio account already absent upstream; healing local state",
			logging.AttrComponent, "zernio",
			"account_id", id)
	}

	updated, err := h.accounts.SoftDelete(reqCtx(c), id, time.Now().UTC())
	if err != nil {
		jobs.ZernioAccountDisconnectFailed.Add(1)
		return err
	}
	if !updated {
		// A concurrent disconnect (another request, or the reconciler seeing the
		// account gone upstream) already soft-deleted this row between GetActive
		// and here. The account is gone, so the caller's intent holds — return
		// success, but skip the event / usage / success telemetry so the
		// concurrent winner isn't double-counted.
		slog.InfoContext(reqCtx(c), "account already disconnected concurrently; skipping duplicate side effects",
			logging.AttrComponent, "zernio",
			"account_id", id)
		return c.SendStatus(fiber.StatusNoContent)
	}

	// Best-effort event + usage; skipped when no worker is wired (e.g. in tests).
	if h.worker != nil {
		h.worker.PublishAccountDisconnected(reqCtx(c), *account)
		h.worker.RecordAccountDisconnect(reqCtx(c), *account)
	}

	jobs.ZernioAccountDisconnectSucceeded.Add(1)
	slog.InfoContext(reqCtx(c), "account disconnected (user-initiated)",
		logging.AttrComponent, "zernio",
		"profile_id", profileID,
		"platform", account.Platform,
		"account_id", id,
		"forced", force)
	return c.SendStatus(fiber.StatusNoContent)
}

// TriggerSync godoc
// @Summary      Trigger a Zernio sync tick
// @Description  Asks the background worker to run a sync at its
// @Description  earliest opportunity. Returns 202 with the previous
// @Description  last_sync_at value so callers can poll for progress.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Success      202  {object}  map[string]string
// @Failure      401  {object}  map[string]string
// @Failure      409  {object}  map[string]string  "integration_disabled"
// @Router       /api/integrations/zernio/sync [post]
func (h *ZernioHandler) TriggerSync(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	prevAt, _, _ := h.settings.Get(reqCtx(c), zernio.SettingLastSyncAt)
	if h.worker != nil {
		h.worker.TriggerNow()
	}
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
		"previousLastSyncAt": prevAt,
	})
}

// RepairProfile godoc
// @Summary      Repair Zernio profile
// @Description  Triggers a fresh Zernio profile bootstrap for operational
// @Description  recovery. Idempotent: a successful repair leaves the
// @Description  integration in the "ok" state.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Success      202  {object}  map[string]string
// @Failure      401  {object}  map[string]string
// @Failure      409  {object}  map[string]string  "integration_disabled"
// @Failure      500  {object}  map[string]string
// @Router       /api/integrations/zernio/profile/repair [post]
func (h *ZernioHandler) RepairProfile(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	if err := h.bootstrapper.Run(reqCtx(c)); err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
		"state": string(h.integ.State()),
	})
}

// redactConnectURL strips the query string from a connect URL so log
// lines record host + path without the short-lived token.
func redactConnectURL(s string) string {
	u, err := url.Parse(s)
	if err != nil {
		return "<invalid url>"
	}
	return u.Scheme + "://" + u.Host + u.Path
}
