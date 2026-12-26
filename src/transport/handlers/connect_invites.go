package handlers

import (
	"context"
	"errors"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/connectinvite"
)

// Connect-link creation and resends send mail on demand, so they are
// throttled per workspace and per client IP.
const (
	connectInvitePerTenant = 20
	connectInvitePerIP     = 30
	connectInviteWindow    = time.Hour
	connectInviteThrottled = "Too many connect links. Please wait a minute and try again."
)

// connectInvites holds the connect-link endpoints' collaborators.
type connectInvites struct {
	svc           *connectinvite.Service
	users         repository.UserRepository
	tenantLimiter *keyedRateLimiter
	ipLimiter     *keyedRateLimiter
	// readLimiter and startLimiter throttle the public link endpoints per IP.
	readLimiter  *keyedRateLimiter
	startLimiter *keyedRateLimiter
}

// WithConnectInvites turns on the connect-link endpoints: owners send a link,
// and whoever owns the social account connects it without an Ogen login.
func (h *ZernioHandler) WithConnectInvites(svc *connectinvite.Service, users repository.UserRepository) *ZernioHandler {
	h.invites = &connectInvites{
		svc:           svc,
		users:         users,
		tenantLimiter: newKeyedRateLimiter(connectInvitePerTenant, connectInviteWindow),
		ipLimiter:     newKeyedRateLimiter(connectInvitePerIP, connectInviteWindow),
		readLimiter:   newKeyedRateLimiter(connectInvitePublicReads, connectInvitePublicSpan),
		startLimiter:  newKeyedRateLimiter(connectInvitePublicStart, connectInvitePublicSpan),
	}
	return h
}

// registerConnectInvites adds the owner's connect-link endpoints to the
// signed-in Zernio group. Every handler checks the caller is an owner.
func (h *ZernioHandler) registerConnectInvites(g fiber.Router) {
	if h.invites == nil {
		return
	}
	g.Post("/connect-invites", h.CreateConnectInvite)
	g.Get("/connect-invites", h.ListConnectInvites)
	g.Get("/connect-invites/:id", h.GetConnectInvite)
	g.Get("/connect-invites/:id/link", h.GetConnectInviteLink)
	g.Post("/connect-invites/:id/resend", h.ResendConnectInvite)
	g.Post("/connect-invites/:id/extend", h.ExtendConnectInvite)
	g.Post("/connect-invites/:id/revoke", h.RevokeConnectInvite)
	g.Delete("/connect-invites/:id", h.DismissConnectInvite)
}

type createConnectInviteRequest struct {
	// Platform is the Zernio platform id, e.g. linkedin.
	Platform string `json:"platform" validate:"required"`
	// ReconnectAccountID makes the link renew this account instead of adding
	// a new one. It must be an active account of the workspace on Platform.
	ReconnectAccountID string `json:"reconnectAccountId"`
	RecipientName      string `json:"recipientName"      validate:"omitempty,max=120"`
	// RecipientEmail gets the link by email from Ogen.
	RecipientEmail string `json:"recipientEmail" validate:"omitempty,email"`
	// Note is shown on the link's page and in its email; 500 characters at most.
	Note string `json:"note"`
	// ExpiresInDays is 1, 7, 14 or 30; 7 when omitted.
	ExpiresInDays int `json:"expiresInDays" enums:"1,7,14,30"`
	// ReplaceInviteID is the inviteId a 409 pending_invite_exists named. It
	// revokes that link if it is still the recipient's usable one. If another
	// link has taken its place, the answer is 409 again naming that one. If
	// none is usable any more, nothing is revoked.
	ReplaceInviteID string `json:"replaceInviteId"`
}

type connectInviteAccountView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Username  string `json:"username,omitempty"`
	AvatarURL string `json:"avatarUrl"`
}

type connectInviteUserView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type connectInviteView struct {
	ID       string `json:"id"`
	Platform string `json:"platform"`
	Kind     string `json:"kind" enums:"connect,reconnect"`
	// ReconnectAccount is the account a reconnect link renews; null for a
	// connect link, or when the account is gone.
	ReconnectAccount *connectInviteAccountView `json:"reconnectAccount"`
	RecipientName    string                    `json:"recipientName"`
	RecipientEmail   string                    `json:"recipientEmail"`
	Note             string                    `json:"note"`
	Status           string                    `json:"status" enums:"pending,opened,connected,failed,revoked,expired"`
	LastErrorCode    string                    `json:"lastErrorCode"`
	EmailStatus      string                    `json:"emailStatus" enums:",sent,bounced"`
	CreatedBy        connectInviteUserView     `json:"createdBy"`
	CreatedAt        time.Time                 `json:"createdAt"`
	ExpiresAt        time.Time                 `json:"expiresAt"`
	OpenedAt         *time.Time                `json:"openedAt"`
	UsedAt           *time.Time                `json:"usedAt"`
	// Account is the account the link connected; null until it connects.
	Account *connectInviteAccountView `json:"account"`
}

type createConnectInviteResponse struct {
	Invite connectInviteView `json:"invite"`
	URL    string            `json:"url"`
}

type connectInvitesResponse struct {
	Items []connectInviteView `json:"items"`
}

type connectInviteDetailResponse struct {
	Invite connectInviteView           `json:"invite"`
	Events []models.ConnectInviteEvent `json:"events"`
}

type connectInviteResponse struct {
	Invite connectInviteView `json:"invite"`
}

type connectInviteLinkResponse struct {
	URL string `json:"url"`
}

type extendConnectInviteRequest struct {
	Days int `json:"days" validate:"required,min=1,max=30"`
}

// CreateConnectInvite godoc
// @Summary      Create a connect link
// @Description  Owner-only. Makes a link whoever owns a social account opens without an Ogen login to connect it to the workspace, or, with reconnectAccountId, to renew that account. With recipientEmail, Ogen emails the link from its address under the owner's name, with replies going to the owner. A recipient holds at most one usable link per platform: a second one answers 409 pending_invite_exists with the first link's inviteId. Creating again with replaceInviteId set to that id revokes it, but only while it is still the usable link; if another link has replaced it since, the answer is 409 naming that one. A new connect counts against the connected_accounts limit; a reconnect doesn't. Telegram connects through its bot, so it has no links.
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        body  body      createConnectInviteRequest   true  "The link"
// @Success      201   {object}  createConnectInviteResponse
// @Failure      400   {object}  map[string]string  "invalid_platform, invalid_expiry or note_too_long"
// @Failure      402   {object}  map[string]string  "connected_accounts limit reached"
// @Failure      403   {object}  map[string]string  "owner role required"
// @Failure      404   {object}  map[string]string  "account_not_found"
// @Failure      409   {object}  map[string]string  "pending_invite_exists (with inviteId) or integration_disabled"
// @Failure      422   {object}  map[string]string  "connect_mode_unsupported"
// @Failure      429   {object}  map[string]string
// @Router       /api/integrations/zernio/connect-invites [post]
func (h *ZernioHandler) CreateConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	var req createConnectInviteRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	if zernio.LookupSupportedPlatform(req.Platform) == nil {
		return fiber.NewError(fiber.StatusBadRequest, "invalid_platform")
	}
	if err := h.linkConnectable(reqCtx(c), req.Platform); err != nil {
		return err
	}
	in := connectinvite.CreateInput{
		Platform:        req.Platform,
		RecipientName:   req.RecipientName,
		RecipientEmail:  req.RecipientEmail,
		Note:            req.Note,
		ExpiresInDays:   req.ExpiresInDays,
		ReplaceInviteID: req.ReplaceInviteID,
	}
	if req.ReconnectAccountID != "" {
		if in.ReconnectAccount, err = h.reconnectAccount(reqCtx(c), req.Platform, req.ReconnectAccountID); err != nil {
			return err
		}
	} else if h.limiter != nil {
		// A link is only worth sending if the account it connects fits the
		// plan; the limit is checked again when the link is started.
		if _, err := requireQuotaAmount(c, h.limiter, "connected_accounts", 1); err != nil {
			return err
		}
	}
	if err := h.throttleConnectInvite(c, caller.TenantID); err != nil {
		return err
	}

	inv, link, err := h.invites.svc.Create(reqCtx(c), caller, in)
	if err != nil {
		return connectInviteError(c, err)
	}
	views, err := h.connectInviteViews(reqCtx(c), []models.ConnectInvite{*inv})
	if err != nil {
		return err
	}
	return c.Status(fiber.StatusCreated).JSON(createConnectInviteResponse{Invite: views[0], URL: link})
}

// ListConnectInvites godoc
// @Summary      List connect links
// @Description  Owner-only. The workspace's connect links, newest first. By default it leaves out dismissed links and links that connected, were revoked or expired more than 30 days ago; include=all lists every link.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        include  query     string  false  "all to list every link"  Enums(all)
// @Success      200      {object}  connectInvitesResponse
// @Failure      403      {object}  map[string]string  "owner role required"
// @Router       /api/integrations/zernio/connect-invites [get]
func (h *ZernioHandler) ListConnectInvites(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	invs, err := h.invites.svc.List(reqCtx(c), caller.TenantID, c.Query("include") == "all")
	if err != nil {
		return err
	}
	views, err := h.connectInviteViews(reqCtx(c), invs)
	if err != nil {
		return err
	}
	return c.JSON(connectInvitesResponse{Items: views})
}

// GetConnectInvite godoc
// @Summary      Get a connect link
// @Description  Owner-only. One connect link with its timeline, oldest event first.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Link id"
// @Success      200  {object}  connectInviteDetailResponse
// @Failure      403  {object}  map[string]string  "owner role required"
// @Failure      404  {object}  map[string]string  "connect_invite_not_found"
// @Router       /api/integrations/zernio/connect-invites/{id} [get]
func (h *ZernioHandler) GetConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	inv, events, err := h.invites.svc.Get(reqCtx(c), caller.TenantID, c.Params("id"))
	if err != nil {
		return connectInviteError(c, err)
	}
	views, err := h.connectInviteViews(reqCtx(c), []models.ConnectInvite{*inv})
	if err != nil {
		return err
	}
	if events == nil {
		events = []models.ConnectInviteEvent{}
	}
	return c.JSON(connectInviteDetailResponse{Invite: views[0], Events: events})
}

// GetConnectInviteLink godoc
// @Summary      Copy a connect link again
// @Description  Owner-only. The link's URL, for a link that hasn't connected and isn't revoked. An expired link still has its URL, to send again after extending it.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Link id"
// @Success      200  {object}  connectInviteLinkResponse
// @Failure      403  {object}  map[string]string  "owner role required"
// @Failure      404  {object}  map[string]string  "connect_invite_not_found"
// @Failure      410  {object}  map[string]string  "link_unavailable"
// @Router       /api/integrations/zernio/connect-invites/{id}/link [get]
func (h *ZernioHandler) GetConnectInviteLink(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	link, err := h.invites.svc.Link(reqCtx(c), caller.TenantID, c.Params("id"))
	if err != nil {
		return connectInviteError(c, err)
	}
	return c.JSON(connectInviteLinkResponse{URL: link})
}

// ResendConnectInvite godoc
// @Summary      Email a connect link again
// @Description  Owner-only. Emails a usable link to its recipient again.
// @Tags         zernio
// @Security     CookieAuth
// @Param        id   path  string  true  "Link id"
// @Success      204
// @Failure      403  {object}  map[string]string  "owner role required"
// @Failure      404  {object}  map[string]string  "connect_invite_not_found"
// @Failure      409  {object}  map[string]string  "no_email, link_closed, link_expired or integration_disabled"
// @Failure      429  {object}  map[string]string
// @Router       /api/integrations/zernio/connect-invites/{id}/resend [post]
func (h *ZernioHandler) ResendConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	if !h.integ.Enabled() {
		return fiber.NewError(fiber.StatusConflict, "integration_disabled")
	}
	if err := h.throttleConnectInvite(c, caller.TenantID); err != nil {
		return err
	}
	if err := h.invites.svc.Resend(reqCtx(c), caller, c.Params("id")); err != nil {
		return connectInviteError(c, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// ExtendConnectInvite godoc
// @Summary      Extend a connect link
// @Description  Owner-only. Moves the link's expiry the given days later, counted from now or from its expiry when that is later, and never past 30 days from now. An expired link becomes usable again and is listed again if it was dismissed, unless its recipient has been sent another usable link for the platform since (409 pending_invite_exists with inviteId).
// @Tags         zernio
// @Accept       json
// @Produce      json
// @Security     CookieAuth
// @Param        id    path      string                      true  "Link id"
// @Param        body  body      extendConnectInviteRequest  true  "Days to add"
// @Success      200   {object}  connectInviteResponse
// @Failure      400   {object}  map[string]string  "invalid days"
// @Failure      403   {object}  map[string]string  "owner role required"
// @Failure      404   {object}  map[string]string  "connect_invite_not_found"
// @Failure      409   {object}  map[string]string  "link_closed or pending_invite_exists"
// @Router       /api/integrations/zernio/connect-invites/{id}/extend [post]
func (h *ZernioHandler) ExtendConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	var req extendConnectInviteRequest
	if err := bindAndValidate(c, &req); err != nil {
		return err
	}
	inv, err := h.invites.svc.Extend(reqCtx(c), caller.TenantID, c.Params("id"), req.Days)
	if err != nil {
		return connectInviteError(c, err)
	}
	return h.respondConnectInvite(c, inv)
}

// RevokeConnectInvite godoc
// @Summary      Revoke a connect link
// @Description  Owner-only. The link stops working. Revoking a revoked link returns it unchanged; a link that connected can't be revoked.
// @Tags         zernio
// @Produce      json
// @Security     CookieAuth
// @Param        id   path      string  true  "Link id"
// @Success      200  {object}  connectInviteResponse
// @Failure      403  {object}  map[string]string  "owner role required"
// @Failure      404  {object}  map[string]string  "connect_invite_not_found"
// @Failure      409  {object}  map[string]string  "link_closed"
// @Router       /api/integrations/zernio/connect-invites/{id}/revoke [post]
func (h *ZernioHandler) RevokeConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	inv, err := h.invites.svc.Revoke(reqCtx(c), caller, c.Params("id"))
	if err != nil {
		return connectInviteError(c, err)
	}
	return h.respondConnectInvite(c, inv)
}

// DismissConnectInvite godoc
// @Summary      Dismiss a connect link
// @Description  Owner-only. Hides a revoked or expired link from the default list; include=all still lists it.
// @Tags         zernio
// @Security     CookieAuth
// @Param        id   path  string  true  "Link id"
// @Success      204
// @Failure      403  {object}  map[string]string  "owner role required"
// @Failure      404  {object}  map[string]string  "connect_invite_not_found"
// @Failure      409  {object}  map[string]string  "link_not_closed"
// @Router       /api/integrations/zernio/connect-invites/{id} [delete]
func (h *ZernioHandler) DismissConnectInvite(c *fiber.Ctx) error {
	caller, err := requireOwner(c, h.invites.users)
	if err != nil {
		return err
	}
	if err := h.invites.svc.Dismiss(reqCtx(c), caller.TenantID, c.Params("id")); err != nil {
		return connectInviteError(c, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (h *ZernioHandler) respondConnectInvite(c *fiber.Ctx, inv *models.ConnectInvite) error {
	views, err := h.connectInviteViews(reqCtx(c), []models.ConnectInvite{*inv})
	if err != nil {
		return err
	}
	return c.JSON(connectInviteResponse{Invite: views[0]})
}

// throttleConnectInvite spends one send from the caller's IP and workspace
// budgets. IP first, so a throttled caller doesn't also spend the workspace's.
func (h *ZernioHandler) throttleConnectInvite(c *fiber.Ctx, tenantID string) error {
	if ok, retry := h.invites.ipLimiter.allow(c.IP()); !ok {
		return tooManyRequests(c, retry, connectInviteThrottled)
	}
	if ok, retry := h.invites.tenantLimiter.allow(tenantID); !ok {
		return tooManyRequests(c, retry, connectInviteThrottled)
	}
	return nil
}

// reconnectAccount returns the workspace's active account id on platform, or
// a 404 account_not_found.
func (h *ZernioHandler) reconnectAccount(ctx context.Context, platform, id string) (*models.SocialAccount, error) {
	profileID, _, err := h.settings.Get(ctx, zernio.SettingProfileID)
	if err != nil {
		return nil, err
	}
	if profileID == "" {
		return nil, fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}
	account, err := h.accounts.GetActive(ctx, profileID, id)
	if err != nil {
		return nil, notFound(err, "account_not_found")
	}
	if account.Platform != platform {
		return nil, fiber.NewError(fiber.StatusNotFound, "account_not_found")
	}
	return account, nil
}

// connectInviteViews shapes links for the owner, naming who created each and
// the accounts they renew or connected.
func (h *ZernioHandler) connectInviteViews(ctx context.Context, invs []models.ConnectInvite) ([]connectInviteView, error) {
	var accountIDs []string
	for _, inv := range invs {
		if inv.ReconnectAccountID != "" {
			accountIDs = append(accountIDs, inv.ReconnectAccountID)
		}
		if inv.SocialAccountID != "" {
			accountIDs = append(accountIDs, inv.SocialAccountID)
		}
	}
	rows, err := h.accounts.ListByIDs(ctx, accountIDs)
	if err != nil {
		return nil, err
	}
	accounts := make(map[string]*connectInviteAccountView, len(rows))
	for _, a := range rows {
		accounts[a.ID] = &connectInviteAccountView{
			ID: a.ID, Name: a.DisplayName, Username: a.Username, AvatarURL: h.avatars.url(ctx, a.AvatarKey),
		}
	}

	creators := map[string]connectInviteUserView{}
	now := time.Now().UTC()
	out := make([]connectInviteView, 0, len(invs))
	for _, inv := range invs {
		creator, ok := creators[inv.CreatedBy]
		if !ok {
			creator = connectInviteUserView{ID: inv.CreatedBy}
			if u, err := h.invites.users.GetByID(ctx, inv.CreatedBy); err == nil {
				creator.Name = u.Name
			}
			creators[inv.CreatedBy] = creator
		}
		v := connectInviteView{
			ID:             inv.ID,
			Platform:       inv.Platform,
			Kind:           inv.Kind(),
			RecipientName:  inv.RecipientName,
			RecipientEmail: inv.RecipientEmail,
			Note:           inv.Note,
			Status:         inv.EffectiveStatus(now),
			LastErrorCode:  inv.LastErrorCode,
			EmailStatus:    inv.EmailStatus,
			CreatedBy:      creator,
			CreatedAt:      inv.CreatedAt,
			ExpiresAt:      inv.ExpiresAt,
			OpenedAt:       inv.OpenedAt,
			UsedAt:         inv.UsedAt,
		}
		if inv.ReconnectAccountID != "" {
			v.ReconnectAccount = accounts[inv.ReconnectAccountID]
		}
		v.Account = connectedAccount(inv, accounts)
		out = append(out, v)
	}
	return out, nil
}

// connectedAccount is the account a link connected: the mirrored account
// once the sync has it, or how it looked when it connected.
func connectedAccount(inv models.ConnectInvite, accounts map[string]*connectInviteAccountView) *connectInviteAccountView {
	if inv.SocialAccountID == "" && inv.AccountDisplay == nil {
		return nil
	}
	if a, ok := accounts[inv.SocialAccountID]; ok {
		return a
	}
	v := &connectInviteAccountView{ID: inv.SocialAccountID}
	if d := inv.AccountDisplay; d != nil {
		v.Name, v.Username, v.AvatarURL = d.Name, d.Username, d.AvatarURL
	}
	return v
}

// connectedViaView is the connect link an account came through.
type connectedViaView struct {
	InviteID       string     `json:"inviteId"`
	RecipientName  string     `json:"recipientName"`
	RecipientEmail string     `json:"recipientEmail"`
	ConnectedAt    *time.Time `json:"connectedAt"`
}

// connectedVia maps the connect links the accounts came through, by link id,
// for an owner; for anyone else, or with connect links off, it maps nothing.
func (h *ZernioHandler) connectedVia(c *fiber.Ctx, accounts []models.SocialAccount) (map[string]*connectedViaView, error) {
	var ids []string
	for _, a := range accounts {
		if a.ConnectedViaInviteID != "" {
			ids = append(ids, a.ConnectedViaInviteID)
		}
	}
	if h.invites == nil || len(ids) == 0 {
		return nil, nil
	}
	// An extra on the list: a caller that can't be read just doesn't get it.
	caller, err := callerUser(c, h.invites.users)
	if err != nil || caller.Role != models.RoleOwner {
		return nil, nil //nolint:nilerr // the list doesn't depend on it
	}
	invs, err := h.invites.svc.Invites.ListByIDs(reqCtx(c), caller.TenantID, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]*connectedViaView, len(invs))
	for _, inv := range invs {
		out[inv.ID] = &connectedViaView{InviteID: inv.ID, RecipientName: inv.RecipientName, RecipientEmail: inv.RecipientEmail, ConnectedAt: inv.UsedAt}
	}
	return out, nil
}

// connectInviteError maps a connect-link use-case error onto its response.
func connectInviteError(c *fiber.Ctx, err error) error {
	if pe, ok := errors.AsType[*connectinvite.PendingExistsError](err); ok {
		return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": pe.Error(), "inviteId": pe.InviteID})
	}
	switch {
	case errors.Is(err, connectinvite.ErrNotFound):
		return fiber.NewError(fiber.StatusNotFound, err.Error())
	case errors.Is(err, connectinvite.ErrInvalidExpiry), errors.Is(err, connectinvite.ErrNoteTooLong):
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	case errors.Is(err, connectinvite.ErrUnavailable):
		return fiber.NewError(fiber.StatusGone, err.Error())
	case errors.Is(err, connectinvite.ErrClosed), errors.Is(err, connectinvite.ErrExpired),
		errors.Is(err, connectinvite.ErrNoEmail), errors.Is(err, connectinvite.ErrNotDismissable):
		return fiber.NewError(fiber.StatusConflict, err.Error())
	}
	return err
}
