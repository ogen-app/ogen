package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/jobs"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/connectinvite"
	"github.com/ogen-app/ogen/src/usecase/connectlink"
)

// This file serves a connect link to its recipient, who has no Ogen login:
// the link's token in the path is the only credential. Every link that can't
// be used answers the same 410, so the endpoints say nothing about why.

// Per-IP budgets for the public link endpoints. Starting a sign-in calls
// Zernio, so it gets the smaller one.
const (
	connectInvitePublicReads = 60
	connectInvitePublicStart = 10
	connectInvitePublicSpan  = time.Minute
)

const linkUnavailable = "link_unavailable"

// registerPublicConnectInvites adds the link's public endpoints. They sit
// outside every auth group.
func (h *ZernioHandler) registerPublicConnectInvites(app *fiber.App) {
	if h.invites == nil {
		return
	}
	r := app.Group("/api/public/connect-invites/:token", h.throttlePublicConnectInvite)
	r.Get("", h.PreviewConnectInvite)
	r.Get("/result", h.ConnectInviteResult)
	r.Post("/opened", h.OpenedConnectInvite)
	r.Post("/start", h.StartConnectInvite)
	r.Get("/pending/:sessionId", h.GetConnectInvitePending)
	r.Post("/pending/:sessionId/select", h.SelectConnectInvitePending)
}

// throttlePublicConnectInvite spends one request from the caller IP's
// budget; starting a sign-in also spends one from the smaller start budget.
func (h *ZernioHandler) throttlePublicConnectInvite(c *fiber.Ctx) error {
	if ok, retry := h.invites.readLimiter.allow(c.IP()); !ok {
		return tooManyRequests(c, retry, "rate_limited")
	}
	if strings.HasSuffix(c.Path(), "/start") {
		if ok, retry := h.invites.startLimiter.allow(c.IP()); !ok {
			return tooManyRequests(c, retry, "rate_limited")
		}
	}
	return c.Next()
}

type publicReconnectAccount struct {
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
	// WaitingPosts counts the account's scheduled posts the reconnect keeps
	// going.
	WaitingPosts int `json:"waitingPosts"`
}

type publicConnectInviteResponse struct {
	WorkspaceName      string                  `json:"workspaceName"`
	SenderName         string                  `json:"senderName"`
	Platform           string                  `json:"platform"`
	Kind               string                  `json:"kind" enums:"connect,reconnect"`
	RecipientFirstName string                  `json:"recipientFirstName"`
	Note               string                  `json:"note"`
	ExpiresAt          time.Time               `json:"expiresAt"`
	ReconnectAccount   *publicReconnectAccount `json:"reconnectAccount,omitempty"`
}

type startConnectInviteResponse struct {
	ConnectURL string `json:"connectUrl"`
}

type publicConnectTarget struct {
	zernio.ConnectTarget
	// AlreadyConnected marks a page the workspace has connected already.
	AlreadyConnected bool `json:"alreadyConnected"`
}

type publicPendingResponse struct {
	Platform string                `json:"platform"`
	Options  []publicConnectTarget `json:"options"`
	// SignedInAs is who signed in to the platform; null when Zernio didn't
	// say.
	SignedInAs *publicSignedInAs `json:"signedInAs"`
}

type publicSignedInAs struct {
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
}

type publicResultAccount struct {
	Name      string `json:"name"`
	Username  string `json:"username,omitempty"`
	AvatarURL string `json:"avatarUrl"`
}

type publicResultResponse struct {
	// Status is connected, or already_connected when every page the sign-in
	// reached was connected to the workspace before (the link stays open).
	Status        string `json:"status" enums:"connected,already_connected"`
	WorkspaceName string `json:"workspaceName"`
	Platform      string `json:"platform"`
	// Accounts is the account the link connected, or the ones that were
	// already connected.
	Accounts []publicResultAccount `json:"accounts"`
}

type publicSelectResponse struct {
	// RedirectTo is the link's done page.
	RedirectTo string `json:"redirectTo"`
}

// PreviewConnectInvite godoc
// @Summary      What a connect link asks for
// @Description  Public. Who sent the link, from which workspace, for which platform, and the account a reconnect link renews. Opening it here doesn't count as opening the link; the page posts /opened once it has rendered, since chat apps fetch links to draw previews. Every link that can't be used, whether unknown, expired, revoked, connected or of a suspended workspace, answers the same 410.
// @Tags         connect-invites
// @Produce      json
// @Param        token  path      string  true  "Link token"
// @Success      200    {object}  publicConnectInviteResponse
// @Failure      410    {object}  map[string]string  "link_unavailable"
// @Failure      429    {object}  map[string]string
// @Router       /api/public/connect-invites/{token} [get]
func (h *ZernioHandler) PreviewConnectInvite(c *fiber.Ctx) error {
	ctx, inv, err := h.resolveConnectInvite(c)
	if err != nil {
		return err
	}
	p, err := h.invites.svc.Preview(ctx, inv)
	if err != nil {
		return err
	}
	resp := publicConnectInviteResponse{
		WorkspaceName:      p.WorkspaceName,
		SenderName:         p.SenderName,
		Platform:           inv.Platform,
		Kind:               inv.Kind(),
		RecipientFirstName: connectinvite.FirstName(inv.RecipientName),
		Note:               inv.Note,
		ExpiresAt:          inv.ExpiresAt,
	}
	if a := p.ReconnectAccount; a != nil {
		waiting, err := h.posts.CountPendingByAccount(ctx, a.ID)
		if err != nil {
			return err
		}
		resp.ReconnectAccount = &publicReconnectAccount{
			Name: accountName(a), AvatarURL: h.avatars.url(ctx, a.AvatarKey), WaitingPosts: int(waiting),
		}
	}
	return c.JSON(resp)
}

// ConnectInviteResult godoc
// @Summary      How a connect link's latest sign-in ended
// @Description  Public. For the link's done page, for 15 minutes after the sign-in ended: connected with the account it connected, or already_connected with the pages that were connected to the workspace before. Any other link, or after that, answers the same 410 as the other link endpoints.
// @Tags         connect-invites
// @Produce      json
// @Param        token  path      string  true  "Link token"
// @Success      200    {object}  publicResultResponse
// @Failure      410    {object}  map[string]string  "link_unavailable"
// @Failure      429    {object}  map[string]string
// @Router       /api/public/connect-invites/{token}/result [get]
func (h *ZernioHandler) ConnectInviteResult(c *fiber.Ctx) error {
	ctx, res, err := h.invites.svc.Result(reqCtx(c), c.Params("token"))
	if errors.Is(err, connectinvite.ErrUnavailable) {
		return fiber.NewError(fiber.StatusGone, linkUnavailable)
	}
	if err != nil {
		return err
	}
	accounts := make([]publicResultAccount, 0, len(res.Accounts))
	for _, a := range res.Accounts {
		accounts = append(accounts, publicResultAccount{Name: a.Name, Username: a.Username, AvatarURL: a.AvatarURL})
	}
	// Once the sync has the account, its own name and picture copy win over
	// how the platform described it at sign-in.
	if a := res.Account; a != nil {
		accounts = []publicResultAccount{{Name: accountName(a), Username: a.Username, AvatarURL: h.avatars.url(ctx, a.AvatarKey)}}
	}
	return c.JSON(publicResultResponse{Status: res.Status, WorkspaceName: res.WorkspaceName, Platform: res.Platform, Accounts: accounts})
}

// OpenedConnectInvite godoc
// @Summary      Mark a connect link opened
// @Description  Public. The link's page calls this once it has rendered; the first call moves a pending link to opened.
// @Tags         connect-invites
// @Param        token  path  string  true  "Link token"
// @Success      204
// @Failure      410    {object}  map[string]string  "link_unavailable"
// @Failure      429    {object}  map[string]string
// @Router       /api/public/connect-invites/{token}/opened [post]
func (h *ZernioHandler) OpenedConnectInvite(c *fiber.Ctx) error {
	ctx, inv, err := h.resolveConnectInvite(c)
	if err != nil {
		return err
	}
	if err := h.invites.svc.MarkOpened(ctx, inv); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// StartConnectInvite godoc
// @Summary      Start signing in through a connect link
// @Description  Public. Makes a fresh sign-in link for the platform and returns it; the browser goes there next. A new connect checks the workspace's connected-accounts limit first. A link can be started again after a failed sign-in, until it connects, expires or is revoked.
// @Tags         connect-invites
// @Produce      json
// @Param        token  path      string  true  "Link token"
// @Success      200    {object}  startConnectInviteResponse
// @Failure      402    {object}  map[string]string  "limit_reached"
// @Failure      409    {object}  map[string]string  "sign_in_busy: another step held the link too long; try again"
// @Failure      410    {object}  map[string]string  "link_unavailable"
// @Failure      429    {object}  map[string]string
// @Failure      503    {object}  map[string]string  "degraded"
// @Router       /api/public/connect-invites/{token}/start [post]
func (h *ZernioHandler) StartConnectInvite(c *fiber.Ctx) error {
	ctx, inv, err := h.resolveConnectInvite(c)
	if err != nil {
		return err
	}
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusServiceUnavailable, "degraded")
	}
	hold, err := h.inviteQuota(ctx, inv)
	if err != nil {
		return err
	}
	if allow, retryAfter := h.rateLimiter.Allow(); !allow {
		return tooManyRequests(c, retryAfter, "rate_limited")
	}

	// A link has one sign-in at a time: on a platform with no selection step
	// every finished sign-in creates an account, so a second start hands
	// back the sign-in already under way instead of opening another.
	var connectURL string
	minted := false
	err = h.invites.svc.Exclusive(ctx, inv, func(ctx context.Context) error {
		if u := h.liveSignIn(ctx, inv); u != "" {
			connectURL = u
			return nil
		}
		u, err := h.mintSignIn(ctx, inv)
		connectURL, minted = u, err == nil
		return err
	})
	if err != nil {
		return startError(ctx, inv, err)
	}
	if minted {
		slog.InfoContext(ctx, "connect invite sign-in started", logging.AttrComponent, "zernio",
			"platform", inv.Platform, "invite", inv.ID, "url", redactConnectURL(connectURL))
		hold.dispatch(ctx)
		if err := h.invites.svc.SignInStarted(ctx, inv); err != nil {
			return err
		}
	}
	return c.JSON(startConnectInviteResponse{ConnectURL: connectURL})
}

// liveSignIn is the sign-in link of the link's session still waiting for
// the platform, or "".
func (h *ZernioHandler) liveSignIn(ctx context.Context, inv *models.ConnectInvite) string {
	sess, err := h.connectSessions.LiveSignInForInvite(ctx, inv.ID, time.Now().UTC())
	if err != nil || len(sess.SealedSecrets) == 0 {
		return ""
	}
	secrets, err := h.openSecrets(sess.SealedSecrets)
	if err != nil {
		return ""
	}
	return secrets.AuthURL
}

// mintSignIn opens a connect session for the link and returns its sign-in
// link, kept sealed on the session.
func (h *ZernioHandler) mintSignIn(ctx context.Context, inv *models.ConnectInvite) (string, error) {
	link, err := h.connectLinks().Create(ctx, connectlink.Request{
		Platform: inv.Platform, InviteID: inv.ID, ReconnectAccountID: inv.ReconnectAccountID,
	})
	if err != nil {
		return "", err
	}
	sealed, err := h.sealSecrets(connectSecrets{AuthURL: link.URL})
	if err != nil {
		return "", err
	}
	sess, err := h.connectSessions.GetLive(ctx, link.SessionID, time.Now().UTC())
	if err != nil {
		return "", err
	}
	sess.SealedSecrets = sealed
	if err := h.connectSessions.Update(ctx, sess); err != nil {
		return "", err
	}
	return link.URL, nil
}

// startError maps a failed start onto its response.
func startError(ctx context.Context, inv *models.ConnectInvite, err error) error {
	if errors.Is(err, connectinvite.ErrUnavailable) {
		return fiber.NewError(fiber.StatusGone, linkUnavailable)
	}
	if errors.Is(err, connectinvite.ErrBusy) {
		return fiber.NewError(fiber.StatusConflict, err.Error())
	}
	if errors.Is(err, connectlink.ErrDegraded) {
		return fiber.NewError(fiber.StatusServiceUnavailable, "degraded")
	}
	if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
		slog.WarnContext(ctx, "connect invite link failed", logging.AttrComponent, "zernio",
			"platform", inv.Platform, "status", apiErr.Status, "reason", apiErr.Message)
		return fiber.NewError(fiber.StatusServiceUnavailable, "degraded")
	}
	return err
}

// GetConnectInvitePending godoc
// @Summary      The pages a connect link's sign-in can connect
// @Description  Public. For a platform where one sign-in reaches several pages or organizations: the choices, each marked alreadyConnected when the workspace has it. The connect session must belong to the link.
// @Tags         connect-invites
// @Produce      json
// @Param        token      path      string  true  "Link token"
// @Param        sessionId  path      string  true  "Connect session id"
// @Success      200        {object}  publicPendingResponse
// @Failure      404        {object}  map[string]string  "connection_not_found"
// @Failure      410        {object}  map[string]string  "link_unavailable"
// @Failure      429        {object}  map[string]string
// @Router       /api/public/connect-invites/{token}/pending/{sessionId} [get]
func (h *ZernioHandler) GetConnectInvitePending(c *fiber.Ctx) error {
	ctx, inv, err := h.resolveConnectInvite(c)
	if err != nil {
		return err
	}
	sess, err := h.invitePendingSession(c, ctx, inv)
	if err != nil {
		return err
	}
	opts, err := h.markConnected(ctx, sess, inv)
	if err != nil {
		return err
	}
	return c.JSON(publicPendingResponse{Platform: sess.Platform, Options: opts, SignedInAs: h.signedInAs(sess)})
}

// SelectConnectInvitePending godoc
// @Summary      Connect the page the recipient picked
// @Description  Public. Attaches the chosen page or organization and closes the link. A link connects one account: when two picks race, one wins and the other answers 410.
// @Tags         connect-invites
// @Accept       json
// @Produce      json
// @Param        token      path      string                   true  "Link token"
// @Param        sessionId  path      string                   true  "Connect session id"
// @Param        body       body      selectConnectionRequest  true  "Chosen target id"
// @Success      200        {object}  publicSelectResponse
// @Failure      400        {object}  map[string]string  "invalid_target"
// @Failure      402        {object}  map[string]string  "limit_reached"
// @Failure      404        {object}  map[string]string  "connection_not_found"
// @Failure      409        {object}  map[string]string  "already_connected, or sign_in_busy"
// @Failure      410        {object}  map[string]string  "link_unavailable"
// @Failure      429        {object}  map[string]string
// @Failure      502        {object}  map[string]string  "integration_degraded"
// @Router       /api/public/connect-invites/{token}/pending/{sessionId}/select [post]
func (h *ZernioHandler) SelectConnectInvitePending(c *fiber.Ctx) error {
	ctx, inv, err := h.resolveConnectInvite(c)
	if err != nil {
		return err
	}
	var req selectConnectionRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	sess, err := h.invitePendingSession(c, ctx, inv)
	if err != nil {
		return err
	}
	opts, err := h.markConnected(ctx, sess, inv)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(opts, func(o publicConnectTarget) bool { return o.ID == req.TargetID })
	if i < 0 {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_target")
	}
	if opts[i].AlreadyConnected {
		return fiber.NewError(fiber.StatusConflict, "already_connected")
	}
	if _, err := h.inviteQuota(ctx, inv); err != nil {
		return err
	}
	secrets, err := h.openSecrets(sess.SealedSecrets)
	if err != nil {
		return err
	}
	target := opts[i].ConnectTarget
	err = h.invites.svc.ConnectOnce(ctx, inv, func() (string, *models.ConnectInviteAccount, error) {
		accountID, err := h.integ.Client.SelectConnectTarget(ctx, sess.Platform, sess.ProfileID, secrets.TempToken, secrets.ConnectToken, target, secrets.UserProfile)
		return accountID, targetDisplay(target), err
	})
	if err != nil {
		if errors.Is(err, connectinvite.ErrUnavailable) {
			return fiber.NewError(fiber.StatusGone, linkUnavailable)
		}
		if errors.Is(err, connectinvite.ErrBusy) {
			return fiber.NewError(fiber.StatusConflict, err.Error())
		}
		jobs.ZernioConnectSelectFailed.Add(1)
		if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
			slog.WarnContext(ctx, "connect select target failed (link picker)", logging.AttrComponent, "zernio",
				"platform", sess.Platform, "status", apiErr.Status, "reason", apiErr.Message)
			return fiber.NewError(http.StatusBadGateway, "integration_degraded")
		}
		return err
	}
	h.recordConnectDefault(ctx, sess.Platform, inv.SocialAccountID, target)
	_ = h.connectSessions.Delete(ctx, sess.ID)
	h.finalizeConnect(ctx)
	jobs.ZernioConnectSelectSucceeded.Add(1)
	done, err := h.invites.svc.PageURL(inv, "/done", nil)
	if err != nil {
		return err
	}
	return c.JSON(publicSelectResponse{RedirectTo: done})
}

// signedInAs is who signed in for sess, from its sealed user profile; nil
// when the profile names nobody.
func (h *ZernioHandler) signedInAs(sess *models.ZernioConnectSession) *publicSignedInAs {
	if len(sess.SealedSecrets) == 0 {
		return nil
	}
	secrets, err := h.openSecrets(sess.SealedSecrets)
	if err != nil {
		return nil
	}
	name, username := zernio.SignedInAs(secrets.UserProfile)
	if name == "" {
		return nil
	}
	return &publicSignedInAs{Name: name, Username: username}
}

// resolveConnectInvite finds the usable link the :token opens and returns a
// context scoped to its workspace.
func (h *ZernioHandler) resolveConnectInvite(c *fiber.Ctx) (context.Context, *models.ConnectInvite, error) {
	ctx, inv, err := h.invites.svc.Resolve(reqCtx(c), c.Params("token"))
	if errors.Is(err, connectinvite.ErrUnavailable) {
		return nil, nil, fiber.NewError(fiber.StatusGone, linkUnavailable)
	}
	return ctx, inv, err
}

// invitePendingSession loads the link's connect session named by :sessionId
// that awaits a pick. Any other session is a 404.
func (h *ZernioHandler) invitePendingSession(c *fiber.Ctx, ctx context.Context, inv *models.ConnectInvite) (*models.ZernioConnectSession, error) {
	sess, err := h.connectSessions.GetLive(ctx, c.Params("sessionId"), time.Now().UTC())
	if err != nil {
		return nil, notFound(err, "connection_not_found")
	}
	if sess.InviteID != inv.ID || sess.TenantID != inv.TenantID || sess.Status != models.ZernioConnectStatusAwaitingSelection {
		return nil, fiber.NewError(fiber.StatusNotFound, "connection_not_found")
	}
	return sess, nil
}

// inviteQuota checks the workspace has room for the account a new-connect
// link adds; a reconnect renews an account it already counts. Over the limit
// is a 402 limit_reached: the recipient can't upgrade someone else's plan.
func (h *ZernioHandler) inviteQuota(ctx context.Context, inv *models.ConnectInvite) (quotaHold, error) {
	if h.limiter == nil || inv.Kind() == models.ConnectInviteKindReconnect {
		return quotaHold{}, nil
	}
	dec, err := h.limiter.RequireAmount(ctx, inv.TenantID, "connected_accounts", 1)
	if err != nil {
		if _, ok := errors.AsType[*entitlements.QuotaExceededError](err); ok {
			return quotaHold{}, fiber.NewError(fiber.StatusPaymentRequired, "limit_reached")
		}
		return quotaHold{}, err
	}
	return quotaHold{limiter: h.limiter, tenantID: inv.TenantID, decision: dec, held: true}, nil
}

// connectLinks is the connect-link use case over the handler's collaborators.
func (h *ZernioHandler) connectLinks() *connectlink.Service {
	return &connectlink.Service{
		Integration:    h.integ,
		Bootstrapper:   h.bootstrapper,
		Settings:       h.settings,
		Sessions:       h.connectSessions,
		CallbackURL:    h.connectCallbackURL,
		NewSessionID:   newConnectSessionID,
		SessionTTL:     connectSessionTTL,
		FastPollWindow: fastPollWindow,
	}
}

// markConnected returns a session's targets, marking the ones the workspace
// has connected already.
func (h *ZernioHandler) markConnected(ctx context.Context, sess *models.ZernioConnectSession, inv *models.ConnectInvite) ([]publicConnectTarget, error) {
	var targets []zernio.ConnectTarget
	if len(sess.Options) > 0 {
		if err := json.Unmarshal(sess.Options, &targets); err != nil {
			return nil, err
		}
	}
	return h.markTargets(ctx, inv, sess.Platform, targets)
}

// markTargets marks the targets the workspace has connected already. The
// account a reconnect link renews isn't one of them: renewing it is the
// link's job.
func (h *ZernioHandler) markTargets(ctx context.Context, inv *models.ConnectInvite, platform string, targets []zernio.ConnectTarget) ([]publicConnectTarget, error) {
	connected, err := h.connectedPlatformIDs(ctx, platform, inv.ReconnectAccountID)
	if err != nil {
		return nil, err
	}
	out := make([]publicConnectTarget, len(targets))
	for i, t := range targets {
		out[i] = publicConnectTarget{ConnectTarget: t, AlreadyConnected: targetConnected(t, connected)}
	}
	return out, nil
}

// connectedPlatformIDs returns the platform-side ids of the workspace's
// active accounts on platform other than exceptAccountID, as Zernio records
// them (platformUserId).
func (h *ZernioHandler) connectedPlatformIDs(ctx context.Context, platform, exceptAccountID string) (map[string]bool, error) {
	profileID, _, err := h.settings.Get(ctx, zernio.SettingProfileID)
	if err != nil || profileID == "" {
		return nil, err
	}
	rows, err := h.accounts.ListActiveByPlatform(ctx, profileID, platform)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, a := range rows {
		if a.ID == exceptAccountID {
			continue
		}
		var raw struct {
			PlatformUserID string `json:"platformUserId"`
		}
		if json.Unmarshal([]byte(a.RawJSON), &raw) == nil && raw.PlatformUserID != "" {
			ids[raw.PlatformUserID] = true
		}
	}
	return ids, nil
}

// targetConnected reports whether a target is one of the connected ids. A
// LinkedIn organization may be recorded by its URN, and a Pinterest board is
// never an account of its own.
func targetConnected(t zernio.ConnectTarget, connected map[string]bool) bool {
	if t.Kind == zernio.KindBoard || len(connected) == 0 {
		return false
	}
	return connected[t.ID] || connected["urn:li:organization:"+t.ID]
}

// targetDisplay is how a picked target looked, kept on the link.
func targetDisplay(t zernio.ConnectTarget) *models.ConnectInviteAccount {
	return &models.ConnectInviteAccount{Name: t.Name, Username: t.Username, AvatarURL: t.AvatarURL}
}

// accountName names an account to people: its display name, or its handle.
func accountName(a *models.SocialAccount) string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	return a.Username
}

// --- sign-in callback for a link ------------------------------------------

// inviteCallback finishes a sign-in a connect link started. It mirrors
// ConnectCallback, but answers on the link's public pages, reads Zernio's
// error, and closes the link with the account it connected.
func (h *ZernioHandler) inviteCallback(c *fiber.Ctx, ctx context.Context, sess *models.ZernioConnectSession) error {
	if h.invites == nil {
		return h.redirectConnectError(c, models.ZernioConnectReturnSettings, sess.Platform, "expired")
	}
	inv, err := h.invites.svc.Load(ctx, sess.TenantID, sess.InviteID)
	if err != nil {
		return h.redirectConnectError(c, models.ZernioConnectReturnSettings, sess.Platform, "expired")
	}
	pages := invitePages{h: h, c: c, inv: inv}

	if pid := c.Query("profileId"); pid != "" && pid != sess.ProfileID {
		_ = h.connectSessions.Delete(ctx, sess.ID)
		return pages.fail(ctx, "mismatch")
	}
	if code := inviteErrorCode(c.Query("error"), c.QueryBool("is_user_fixable", false)); code != "" {
		_ = h.connectSessions.Delete(ctx, sess.ID)
		slog.InfoContext(ctx, "connect invite sign-in failed", logging.AttrComponent, "zernio",
			"platform", sess.Platform, "invite", inv.ID, "zernioError", c.Query("error"), "code", code)
		return pages.fail(ctx, code)
	}
	if sess.Status == models.ZernioConnectStatusAwaitingSelection {
		return pages.picker(sess.ID)
	}
	if sess.Status != models.ZernioConnectStatusPendingAuth {
		return pages.done(false)
	}

	if c.Query("step") == "" || !zernio.SupportsConnectSelect(sess.Platform) {
		// The platform created the account during sign-in, so the link closes
		// with it even when it was revoked meanwhile. The session goes once
		// that is recorded, so a failed write can be retried by reloading.
		var display *models.ConnectInviteAccount
		if name := c.Query("username"); name != "" {
			display = &models.ConnectInviteAccount{Name: name, Username: name}
		}
		if err := h.invites.svc.Connected(ctx, inv, c.Query("accountId"), display); err != nil {
			return err
		}
		_ = h.connectSessions.Delete(ctx, sess.ID)
		h.finalizeConnect(ctx)
		jobs.ZernioConnectAutoFinalized.Add(1)
		return pages.done(false)
	}
	return h.inviteSelectStep(c, ctx, sess, pages)
}

// inviteSelectStep lists the pages a sign-in reaches and connects the only
// one, or sends the recipient to the link's picker.
func (h *ZernioHandler) inviteSelectStep(c *fiber.Ctx, ctx context.Context, sess *models.ZernioConnectSession, pages invitePages) error {
	inv := pages.inv
	if inv.Closed() {
		_ = h.connectSessions.Delete(ctx, sess.ID)
		return pages.landing(nil)
	}
	connectToken := c.Query("connect_token")
	sel, err := h.integ.Client.ListConnectTargets(ctx, sess.Platform, sess.ProfileID, zernio.ConnectCallback{
		TempToken:        c.Query("tempToken"),
		ConnectToken:     connectToken,
		UserProfile:      rawJSONParam(c.Query("userProfile")),
		PendingDataToken: c.Query("pendingDataToken"),
		Organizations:    rawJSONParam(c.Query("organizations")),
		Boards:           rawJSONParam(c.Query("boards")),
	})
	if err != nil {
		if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
			_ = h.connectSessions.Delete(ctx, sess.ID)
			return pages.fail(ctx, connectErrorCodeForStatus(apiErr.Status))
		}
		return err
	}
	targets, err := h.markTargets(ctx, inv, sess.Platform, sel.Targets)
	if err != nil {
		return err
	}
	switch {
	case len(targets) == 0:
		_ = h.connectSessions.Delete(ctx, sess.ID)
		return pages.fail(ctx, "no_targets")
	case !slices.ContainsFunc(targets, func(t publicConnectTarget) bool { return !t.AlreadyConnected }):
		_ = h.connectSessions.Delete(ctx, sess.ID)
		// The done page names them; the link stays open.
		accounts := make([]models.ConnectInviteAccount, 0, len(targets))
		for _, t := range targets {
			accounts = append(accounts, *targetDisplay(t.ConnectTarget))
		}
		if err := h.invites.svc.AlreadyConnected(ctx, inv, accounts); err != nil {
			slog.WarnContext(ctx, "connect invite already-connected not recorded", logging.AttrComponent, "zernio", logging.AttrError, err)
		}
		return pages.done(true)
	case len(targets) == 1:
		return h.inviteConnectOnly(ctx, sess, pages, sel, targets[0].ConnectTarget, connectToken)
	}

	sealed, err := h.sealSecrets(connectSecrets{ConnectToken: connectToken, TempToken: sel.TempToken, UserProfile: sel.UserProfile})
	if err != nil {
		return err
	}
	optsJSON, err := json.Marshal(sel.Targets)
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
	return pages.picker(sess.ID)
}

// inviteConnectOnly connects the one page a sign-in reaches. The session
// ends with every outcome the link's page explains; an unexpected error keeps
// it, so reloading the callback tries again.
func (h *ZernioHandler) inviteConnectOnly(ctx context.Context, sess *models.ZernioConnectSession, pages invitePages, sel zernio.ConnectSelection, target zernio.ConnectTarget, connectToken string) error {
	inv := pages.inv
	end := func() { _ = h.connectSessions.Delete(ctx, sess.ID) }
	if _, err := h.inviteQuota(ctx, inv); err != nil {
		if fe, ok := errors.AsType[*fiber.Error](err); ok && fe.Code == fiber.StatusPaymentRequired {
			end()
			return pages.fail(ctx, "limit_reached")
		}
		return err
	}
	err := h.invites.svc.ConnectOnce(ctx, inv, func() (string, *models.ConnectInviteAccount, error) {
		accountID, err := h.integ.Client.SelectConnectTarget(ctx, sess.Platform, sess.ProfileID, sel.TempToken, connectToken, target, sel.UserProfile)
		return accountID, targetDisplay(target), err
	})
	if err != nil {
		// Unavailable, or another step holds the link and will settle it: the
		// link's page shows where it stands.
		if errors.Is(err, connectinvite.ErrUnavailable) || errors.Is(err, connectinvite.ErrBusy) {
			end()
			return pages.landing(nil)
		}
		jobs.ZernioConnectSelectFailed.Add(1)
		if apiErr, ok := errors.AsType[*zernio.APIError](err); ok {
			end()
			return pages.fail(ctx, connectErrorCodeForStatus(apiErr.Status))
		}
		return err
	}
	end()
	h.recordConnectDefault(ctx, sess.Platform, inv.SocialAccountID, target)
	h.finalizeConnect(ctx)
	jobs.ZernioConnectAutoFinalized.Add(1)
	jobs.ZernioConnectSelectSucceeded.Add(1)
	return pages.done(false)
}

// inviteErrorCode maps the error Zernio's sign-in redirect carries onto the
// link page's code; "" when there is none.
func inviteErrorCode(zernioErr string, userFixable bool) string {
	switch zernioErr {
	case "":
		return ""
	case "reconnect_account_mismatch":
		return "wrong_account"
	case "oauth_denied", "access_denied", "user_denied", "user_cancelled":
		return "cancelled"
	}
	if userFixable {
		return "permission"
	}
	return "upstream"
}

// invitePages redirects the browser to a link's public pages.
type invitePages struct {
	h   *ZernioHandler
	c   *fiber.Ctx
	inv *models.ConnectInvite
}

func (p invitePages) redirect(path string, q url.Values) error {
	u, err := p.h.invites.svc.PageURL(p.inv, path, q)
	if err != nil {
		return err
	}
	return p.c.Redirect(u, fiber.StatusFound)
}

// landing is the link's page; with an error it explains what went wrong.
func (p invitePages) landing(q url.Values) error { return p.redirect("", q) }

// fail records the failed sign-in and shows it on the link's page.
func (p invitePages) fail(ctx context.Context, code string) error {
	if err := p.h.invites.svc.Fail(ctx, p.inv, code); err != nil {
		slog.WarnContext(ctx, "connect invite failure not recorded", logging.AttrComponent, "zernio", logging.AttrError, err)
	}
	return p.landing(url.Values{"error": {code}})
}

func (p invitePages) picker(sessionID string) error {
	return p.redirect("/choose", url.Values{"c": {sessionID}})
}

// done is the link's done page; already says every page the sign-in reached
// was connected before.
func (p invitePages) done(already bool) error {
	var q url.Values
	if already {
		q = url.Values{"already": {"1"}}
	}
	return p.redirect("/done", q)
}
