package handlers

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/jobs"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// This file implements the CON-217 headless connect flow: the browser-facing
// OAuth callback that drives target selection server-side, and the in-Ogen
// picker endpoints for the multi-target case. The connect-link mint lives in
// CreateConnectLink (zernio.go); everything after the user authorizes lands
// here.

// connectSecrets is the sealed payload persisted while a connect awaits an
// in-Ogen pick. These are Zernio's short-lived secrets — never returned to the
// browser, never logged.
type connectSecrets struct {
	ConnectToken string          `json:"connectToken"`
	TempToken    string          `json:"tempToken"`
	UserProfile  json.RawMessage `json:"userProfile,omitempty"`
	// AuthURL is the sign-in link a connect link's session handed out, kept
	// while the sign-in is under way so a second start reuses it.
	AuthURL string `json:"authUrl,omitempty"`
}

// ConnectCallback is Zernio's headless post-OAuth redirect target.
// It is unauthenticated at the cookie layer — the browser may drop the session
// cookie across the cross-site redirect — and instead authenticates via the
// unguessable connect-session id (ogen_cn), from which it resolves the tenant.
//
// Outcomes (all end in a 302 to the SPA):
//   - non-selection platform / already finalized → finalize, success landing
//   - selection platform, exactly one target     → auto-select, success landing
//   - selection platform, 2+ targets             → stash + picker landing
//   - stale/expired/mismatch/upstream failure     → error landing
//
// ConnectCallback godoc
// @Summary      Zernio headless OAuth callback
// @Description  Browser redirect target from Zernio after the user authorizes a
// @Description  platform (headless mode). Authenticated by the opaque connect
// @Description  session id (ogen_cn), not a cookie. Drives any secondary target
// @Description  selection server-side, then 302s to the SPA (success or picker).
// @Tags         zernio
// @Param        ogen_cn  query  string  true  "Connect session id"
// @Success      302  "Redirect to SPA success or picker page"
// @Router       /api/integrations/zernio/connect/callback [get]
func (h *ZernioHandler) ConnectCallback(c *fiber.Ctx) error {
	jobs.ZernioConnectCallbackReceived.Add(1)

	cn := c.Query("ogen_cn")
	if cn == "" {
		return h.redirectConnectError(c, models.ZernioConnectReturnSettings, "", "missing_session")
	}
	now := time.Now().UTC()
	sess, err := h.connectSessions.GetLive(reqCtx(c), cn, now)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jobs.ZernioConnectSessionExpired.Add(1)
			return h.redirectConnectError(c, models.ZernioConnectReturnSettings, "", "expired")
		}
		return err
	}

	// Resolve the tenant FROM the row: the browser round-tripped through Zernio
	// without our session, so the opaque id is the capability that re-scopes us.
	ctx := tenantctx.With(reqCtx(c), sess.TenantID)

	// A connect link's recipient has no Ogen login, so a sign-in started
	// from a link answers on the link's public pages.
	if sess.InviteID != "" {
		return h.inviteCallback(c, ctx, sess)
	}

	// Defense in depth: the profile Zernio echoes back must match the session's.
	if pid := c.Query("profileId"); pid != "" && pid != sess.ProfileID {
		slog.WarnContext(ctx, "connect callback profile mismatch",
			logging.AttrComponent, "zernio", "connectionId", cn, "platform", sess.Platform)
		_ = h.connectSessions.Delete(ctx, cn)
		return h.redirectConnectError(c, sess.ReturnTo, sess.Platform, "mismatch")
	}

	// Already consumed (double redirect / retry). If the session is still
	// awaiting an in-Ogen pick, send the user back to the picker — the account
	// is NOT attached until they choose, so a "connected" landing would be a
	// lie and would strand them away from the selection. Any other non-pending
	// status is a replayed finished step → idempotent success landing.
	if sess.Status == models.ZernioConnectStatusAwaitingSelection {
		return h.redirectPicker(c, sess.ReturnTo, cn)
	}
	if sess.Status != models.ZernioConnectStatusPendingAuth {
		return h.redirectConnectSuccess(c, sess.ReturnTo, sess.Platform)
	}

	step := c.Query("step")
	if step == "" || !zernio.SupportsConnectSelect(sess.Platform) {
		// No secondary selection — the account was created upstream during OAuth.
		_ = h.connectSessions.Delete(ctx, cn)
		h.finalizeConnect(ctx)
		jobs.ZernioConnectAutoFinalized.Add(1)
		slog.InfoContext(ctx, "connect finalized (no selection)",
			logging.AttrComponent, "zernio", "platform", sess.Platform, "profile", sess.ProfileID)
		return h.redirectConnectSuccess(c, sess.ReturnTo, sess.Platform)
	}

	// Selection platform: list the targets and drive the pick ourselves so no
	// Zernio screen ever appears.
	connectToken := c.Query("connect_token")
	rawUserProfileParam := c.Query("userProfile")
	cb := zernio.ConnectCallback{
		TempToken:        c.Query("tempToken"),
		ConnectToken:     connectToken,
		UserProfile:      rawJSONParam(rawUserProfileParam),
		PendingDataToken: c.Query("pendingDataToken"),
		Organizations:    rawJSONParam(c.Query("organizations")),
		Boards:           rawJSONParam(c.Query("boards")),
	}

	sel, err := h.integ.Client.ListConnectTargets(ctx, sess.Platform, sess.ProfileID, cb)
	if err != nil {
		if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
			code := connectErrorCodeForStatus(apiErr.Status)
			slog.WarnContext(ctx, "connect list targets failed",
				logging.AttrComponent, "zernio", "platform", sess.Platform,
				"status", apiErr.Status, "reason", apiErr.Message, "code", code)
			return h.redirectConnectError(c, sess.ReturnTo, sess.Platform, code)
		}
		return err
	}
	tempToken, userProfile, targets := sel.TempToken, sel.UserProfile, sel.Targets

	switch {
	case len(targets) == 0:
		_ = h.connectSessions.Delete(ctx, cn)
		return h.redirectConnectError(c, sess.ReturnTo, sess.Platform, "no_targets")

	case len(targets) == 1:
		accountID, err := h.integ.Client.SelectConnectTarget(ctx, sess.Platform, sess.ProfileID, tempToken, connectToken, targets[0], userProfile)
		if err != nil {
			jobs.ZernioConnectSelectFailed.Add(1)
			if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
				code := connectErrorCodeForStatus(apiErr.Status)
				slog.WarnContext(ctx, "connect select target failed (single target)",
					logging.AttrComponent, "zernio", "platform", sess.Platform,
					"status", apiErr.Status, "reason", apiErr.Message, "code", code,
					"userProfileParamPresent", rawUserProfileParam != "", "userProfileSent", len(userProfile) > 0)
				return h.redirectConnectError(c, sess.ReturnTo, sess.Platform, code)
			}
			return err
		}
		h.recordConnectDefault(ctx, sess.Platform, accountID, targets[0])
		_ = h.connectSessions.Delete(ctx, cn)
		h.finalizeConnect(ctx)
		jobs.ZernioConnectAutoFinalized.Add(1)
		jobs.ZernioConnectSelectSucceeded.Add(1)
		slog.InfoContext(ctx, "connect finalized (single target)",
			logging.AttrComponent, "zernio", "platform", sess.Platform, "profile", sess.ProfileID)
		return h.redirectConnectSuccess(c, sess.ReturnTo, sess.Platform)

	default:
		sealed, err := h.sealSecrets(connectSecrets{ConnectToken: connectToken, TempToken: tempToken, UserProfile: userProfile})
		if err != nil {
			return err
		}
		optsJSON, err := json.Marshal(targets)
		if err != nil {
			return err
		}
		sess.Status = models.ZernioConnectStatusAwaitingSelection
		sess.SealedSecrets = sealed
		sess.Options = optsJSON
		if err := h.connectSessions.Update(ctx, sess); err != nil {
			return err
		}
		jobs.ZernioConnectSelectorShown.Add(1)
		slog.InfoContext(ctx, "connect awaiting selection",
			logging.AttrComponent, "zernio", "platform", sess.Platform, "connectionId", cn, "targets", len(targets))
		return h.redirectPicker(c, sess.ReturnTo, cn)
	}
}

type pendingConnectionResponse struct {
	Platform string                 `json:"platform"`
	Options  []zernio.ConnectTarget `json:"options"`
	// ReturnTo is where to go once an account is picked: "" for Settings,
	// "onboarding" for setup after signup.
	ReturnTo string `json:"returnTo" enums:",onboarding"`
}

// GetPendingConnection returns the selectable targets for an awaiting-selection
// connect session, scoped to the caller's tenant. It never returns
// the sealed Zernio tokens.
//
// GetPendingConnection godoc
// @Summary      List a pending connect's selectable targets
// @Description  Backs the in-Ogen picker for a multi-target connect (LinkedIn
// @Description  orgs, Facebook pages). Returns display fields only.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id   path   string  true  "Connect session id"
// @Success      200  {object}  pendingConnectionResponse
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "connection_not_found"
// @Failure      409  {object}  map[string]string  "integration_disabled"
// @Router       /api/integrations/zernio/connect/pending/{id} [get]
func (h *ZernioHandler) GetPendingConnection(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	sess, err := h.loadPendingForTenant(c)
	if err != nil {
		return err
	}
	var opts []zernio.ConnectTarget
	if len(sess.Options) > 0 {
		if err := json.Unmarshal(sess.Options, &opts); err != nil {
			return err
		}
	}
	return c.JSON(pendingConnectionResponse{Platform: sess.Platform, Options: opts, ReturnTo: sess.ReturnTo})
}

type selectConnectionRequest struct {
	TargetID string `json:"targetId" validate:"required"`
}

// SelectPendingConnection finalizes a multi-target connect by attaching the
// chosen target. It decrypts the stored Zernio tokens server-side,
// calls Zernio's select endpoint, then deletes the session and nudges the sync
// worker so the account mirrors quickly.
//
// SelectPendingConnection godoc
// @Summary      Finalize a pending connect by selecting a target
// @Description  Attaches the chosen target (page/org) to the tenant's profile.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path   string                    true  "Connect session id"
// @Param        body  body   selectConnectionRequest   true  "Chosen target id"
// @Success      200  {object}  map[string]string
// @Failure      400  {object}  map[string]string  "invalid_target"
// @Failure      401  {object}  map[string]string
// @Failure      404  {object}  map[string]string  "connection_not_found"
// @Failure      409  {object}  map[string]string  "integration_disabled"
// @Failure      502  {object}  map[string]string  "integration_degraded"
// @Router       /api/integrations/zernio/connect/pending/{id}/select [post]
func (h *ZernioHandler) SelectPendingConnection(c *fiber.Ctx) error {
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	var req selectConnectionRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	sess, err := h.loadPendingForTenant(c)
	if err != nil {
		return err
	}

	var opts []zernio.ConnectTarget
	if len(sess.Options) > 0 {
		if err := json.Unmarshal(sess.Options, &opts); err != nil {
			return err
		}
	}
	i := slices.IndexFunc(opts, func(o zernio.ConnectTarget) bool { return o.ID == req.TargetID })
	if i < 0 {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_target")
	}

	secrets, err := h.openSecrets(sess.SealedSecrets)
	if err != nil {
		return err
	}
	accountID, err := h.integ.Client.SelectConnectTarget(reqCtx(c), sess.Platform, sess.ProfileID, secrets.TempToken, secrets.ConnectToken, opts[i], secrets.UserProfile)
	if err != nil {
		jobs.ZernioConnectSelectFailed.Add(1)
		if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
			slog.WarnContext(reqCtx(c), "connect select target failed (picker)",
				logging.AttrComponent, "zernio", "platform", sess.Platform,
				"connectionId", sess.ID, "status", apiErr.Status, "reason", apiErr.Message)
			return fiber.NewError(http.StatusBadGateway, "integration_degraded")
		}
		return err
	}

	h.recordConnectDefault(reqCtx(c), sess.Platform, accountID, opts[i])
	_ = h.connectSessions.Delete(reqCtx(c), sess.ID)
	h.finalizeConnect(reqCtx(c))
	jobs.ZernioConnectSelectSucceeded.Add(1)
	slog.InfoContext(reqCtx(c), "connect finalized (picker selection)",
		logging.AttrComponent, "zernio", "platform", sess.Platform, "connectionId", sess.ID)
	return c.JSON(fiber.Map{"platform": sess.Platform, "status": "connected"})
}

// loadPendingForTenant loads an awaiting-selection session by :id, asserting it
// is live and belongs to the caller's tenant. Any miss returns 404 without
// revealing whether the id exists for another tenant.
func (h *ZernioHandler) loadPendingForTenant(c *fiber.Ctx) (*models.ZernioConnectSession, error) {
	id := c.Params("id")
	if id == "" {
		return nil, fiber.NewError(fiber.StatusNotFound, "connection_not_found")
	}
	sess, err := h.connectSessions.GetLive(reqCtx(c), id, time.Now().UTC())
	if err != nil {
		return nil, notFound(err, "connection_not_found")
	}
	tenantID, ok := tenantctx.From(reqCtx(c))
	// A sign-in started from a connect link finishes on the link's picker,
	// which closes the link.
	if !ok || sess.TenantID != tenantID || sess.Status != models.ZernioConnectStatusAwaitingSelection || sess.InviteID != "" {
		return nil, fiber.NewError(fiber.StatusNotFound, "connection_not_found")
	}
	return sess, nil
}

// healthCheckDelay is how long after a connect the workspace's account health
// is checked: long enough for the sync, which ticks every few seconds after a
// connect, to mirror a new or revived account, so the check finds it.
const healthCheckDelay = 30 * time.Second

// finalizeConnect tightens the sync cadence and nudges the worker so the freshly
// connected account mirrors into the local table quickly. Mirroring (and the
// account-connected event + usage) stays the sync/reconcile path's job — this
// adds no duplicate write. It also queues a health check of the workspace's
// accounts, so a reconnected account stops showing the health it had before.
func (h *ZernioHandler) finalizeConnect(ctx context.Context) {
	tid, ok := tenantctx.From(ctx)
	if ok {
		h.integ.BumpFastUntil(tid, time.Now().Add(fastPollWindow))
	}
	if h.worker != nil {
		h.worker.TriggerNow()
	}
	if ok {
		h.queueHealthCheck(ctx, tid)
	}
}

// queueHealthCheck asks for a health check of the tenant's accounts in
// healthCheckDelay. A failure is logged and the connect goes on: the next
// sweep checks them anyway.
func (h *ZernioHandler) queueHealthCheck(ctx context.Context, tenantID string) {
	if h.healthChecks == nil || h.settings == nil {
		return
	}
	profileID, _, err := h.settings.Get(ctx, zernio.SettingProfileID)
	if err == nil && profileID == "" {
		return
	}
	if err == nil {
		err = h.healthChecks.EnqueueConnectionHealthCheck(ctx, tenantID, profileID, time.Now().Add(healthCheckDelay))
	}
	if err != nil {
		slog.WarnContext(ctx, "connect health check not queued", logging.AttrComponent, "zernio", logging.AttrError, err)
	}
}

// --- URL builders -----------------------------------------------------------

func (h *ZernioHandler) spaBase() string { return strings.TrimRight(h.appBaseURL, "/") }

// connectCallbackURL is the absolute backend callback Zernio redirects to after
// OAuth, carrying the connect-session id. It must resolve to the API host
// (same-origin with the SPA in the default deploy).
func (h *ZernioHandler) connectCallbackURL(sessionID string) string {
	return h.spaBase() + "/api/integrations/zernio/connect/callback?ogen_cn=" + url.QueryEscape(sessionID)
}

// returnPage is the SPA page a connect returns to: Settings, or setup after
// signup.
func returnPage(returnTo string) string {
	if returnTo == models.ZernioConnectReturnOnboarding {
		return "/onboarding"
	}
	return "/workspace-settings"
}

func (h *ZernioHandler) redirectConnectSuccess(c *fiber.Ctx, returnTo, platform string) error {
	return c.Redirect(h.spaBase()+returnPage(returnTo)+"?connected="+url.QueryEscape(platform), fiber.StatusFound)
}

// connectErrorCodeForStatus maps a Zernio select-step HTTP status to the SPA
// connect_error code that best explains the failure, so the user gets advice
// that matches the actual cause instead of a blanket "try again in a moment".
//
//   - 5xx / 408 / 429 → "upstream": a transient reach-the-platform blip; a plain
//     retry can succeed (this is the only case where "try again" is honest).
//   - 401 → "expired": the short-lived tempToken/connect_token no longer
//     authorizes the pick — the link went stale, so the user must reconnect
//     (reuses the existing expired-link copy).
//   - 403 / 400 (and other 4xx) → "permission": the platform did not grant a
//     page/profile we can attach — Page access was not granted on the consent
//     screen, or the account administers nothing postable. A blind retry of the
//     same authorization won't fix it; the user must reconnect and grant access.
//
// The precise Zernio reason is logged at each call site; this only picks the
// user-facing bucket.
func connectErrorCodeForStatus(status int) string {
	switch status {
	case http.StatusUnauthorized:
		return "expired"
	case http.StatusForbidden, http.StatusBadRequest:
		return "permission"
	}
	return "upstream"
}

func (h *ZernioHandler) redirectConnectError(c *fiber.Ctx, returnTo, platform, code string) error {
	u := h.spaBase() + returnPage(returnTo) + "?connect_error=" + url.QueryEscape(code)
	if platform != "" {
		u += "&platform=" + url.QueryEscape(platform)
	}
	return c.Redirect(u, fiber.StatusFound)
}

// redirectPicker opens the account picker, which lives under Settings; a
// connect started from setup tells it where to go once an account is picked.
func (h *ZernioHandler) redirectPicker(c *fiber.Ctx, returnTo, connectionID string) error {
	u := h.spaBase() + "/workspace-settings/connect/" + url.PathEscape(connectionID)
	if returnTo != models.ZernioConnectReturnSettings {
		u += "?returnTo=" + url.QueryEscape(returnTo)
	}
	return c.Redirect(u, fiber.StatusFound)
}

// --- token sealing ----------------------------------------------------------

// sealSecrets envelope-encrypts the connect secrets bundle for at-rest storage.
func (h *ZernioHandler) sealSecrets(s connectSecrets) ([]byte, error) {
	plain, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return h.cipher.Seal(plain)
}

// openSecrets reverses sealSecrets.
func (h *ZernioHandler) openSecrets(sealed []byte) (connectSecrets, error) {
	plain, err := h.cipher.Open(sealed)
	if err != nil {
		return connectSecrets{}, err
	}
	var s connectSecrets
	if err := json.Unmarshal(plain, &s); err != nil {
		return connectSecrets{}, err
	}
	return s, nil
}

// --- small helpers ----------------------------------------------------------

// newConnectSessionID returns a 256-bit unguessable, URL-safe session id. It
// doubles as the OAuth-callback capability and the picker path segment.
func newConnectSessionID() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// rawJSONParam normalizes a JSON-valued callback param — userProfile, or
// LinkedIn's inline organizations — into raw JSON. userProfile is the object
// Zernio's select POST requires. Zernio rejects a missing object with
// "Invalid input: expected object, received undefined", so dropping this field
// (as an earlier over-strict version did) breaks every single-target Facebook /
// LinkedIn connect.
//
// The value is URL-encoded JSON that can reach us still percent-escaped after
// the handler's single decode — Zernio's already-encoded JSON gets re-encoded
// when appended to our redirect_url, and one decode then leaves stray %XX so it
// is not yet valid JSON. URL-safe tokens (tempToken/connect_token) survive the
// extra encoding unchanged, which is exactly why the list call works while this
// field alone arrives broken. Decode again (bounded) until it parses; return nil
// only when the param is absent or unrecoverable.
func rawJSONParam(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	// Validate the value as-is, then after each of up to 4 URL-decode passes.
	// The check sits at the TOP of the loop so the result of the LAST decode is
	// still tested before we give up — a value that only becomes valid on the
	// final pass must not be decoded and then discarded. The loop always
	// terminates: any QueryUnescape that changes nothing (or errors) returns,
	// and the pass count is bounded.
	for i := 0; ; i++ {
		if s == "" {
			return nil
		}
		if json.Valid([]byte(s)) {
			return json.RawMessage(s)
		}
		if i == 4 {
			return nil
		}
		dec, err := url.QueryUnescape(s)
		if err != nil || dec == s {
			return nil
		}
		s = strings.TrimSpace(dec)
	}
}
