package connectinvite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// This file holds the side of a link that its recipient uses, without an Ogen
// login: the link's token is the only credential.

// How long a sign-in step waits for a link another step holds, and how often
// it tries again meanwhile. A holder is done in about one Zernio call.
const (
	lockWait  = 10 * time.Second
	lockRetry = 100 * time.Millisecond
)

// ErrBusy means another sign-in step held the link for longer than a step
// waits.
var ErrBusy = errors.New("sign_in_busy")

// Resolve returns the link a token opens, scoped to its workspace in the
// returned context. Every link that can't be used answers ErrUnavailable:
// unknown, expired, revoked, connected, or a workspace that isn't active.
func (s *Service) Resolve(ctx context.Context, token string) (context.Context, *models.ConnectInvite, error) {
	if token == "" {
		return ctx, nil, ErrUnavailable
	}
	inv, err := s.Invites.GetByHash(ctx, models.HashInvitationToken(token))
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, ErrUnavailable
	}
	if err != nil {
		return ctx, nil, err
	}
	if err := s.checkUsable(ctx, inv); err != nil {
		return ctx, nil, err
	}
	return tenantctx.With(ctx, inv.TenantID), inv, nil
}

// checkUsable answers ErrUnavailable for a link that is closed or expired,
// or whose workspace isn't active.
func (s *Service) checkUsable(ctx context.Context, inv *models.ConnectInvite) error {
	if !inv.Usable(s.now()) {
		return ErrUnavailable
	}
	return s.checkWorkspace(ctx, inv)
}

// checkWorkspace answers ErrUnavailable for a link whose workspace isn't
// active.
func (s *Service) checkWorkspace(ctx context.Context, inv *models.ConnectInvite) error {
	status, err := s.Tenants.GetStatus(ctx, inv.TenantID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != models.TenantStatusActive) {
		return ErrUnavailable
	}
	return err
}

// Exclusive runs fn while holding the link, so one sign-in step changes it at
// a time. The link is checked again once held: one that can no longer be
// used answers ErrUnavailable without running fn. A step that finds the link
// held doesn't wait on it with a connection open (the holder needs pool
// connections to finish); it lets go and tries again shortly, and answers
// ErrBusy if the link stays held past LockWait.
func (s *Service) Exclusive(ctx context.Context, inv *models.ConnectInvite, fn func(ctx context.Context) error) error {
	return s.exclusive(ctx, inv, func(ctx context.Context, _ bun.Tx) error { return fn(ctx) })
}

func (s *Service) exclusive(ctx context.Context, inv *models.ConnectInvite, fn func(ctx context.Context, tx bun.Tx) error) error {
	wait := s.LockWait
	if wait <= 0 {
		wait = lockWait
	}
	deadline := time.Now().Add(wait)
	for {
		err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			cur, err := s.Invites.TryLockTx(ctx, tx, inv.TenantID, inv.ID)
			if err != nil {
				return err
			}
			if err := s.checkUsable(ctx, cur); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
		if !errors.Is(err, repository.ErrLocked) {
			return err
		}
		if time.Now().After(deadline) {
			return ErrBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(lockRetry):
		}
	}
}

// resultWindow is how long after a sign-in ends its link's done page can
// still read how it ended.
const resultWindow = 15 * time.Minute

// signInOutcomes are the events that end or start a sign-in through a link;
// the newest says how the latest one went.
var signInOutcomes = []string{
	models.ConnectInviteEventSignInStarted, models.ConnectInviteEventFailed,
	models.ConnectInviteEventConnected, models.ConnectInviteEventAlreadyConnected,
}

// AlreadyConnected records a sign-in through inv whose every page the
// workspace has already. The link stays open; the done page names accounts.
func (s *Service) AlreadyConnected(ctx context.Context, inv *models.ConnectInvite, accounts []models.ConnectInviteAccount) error {
	if err := s.addEventTx(ctx, s.DB, inv, models.ConnectInviteEventAlreadyConnected, "", map[string]any{"accounts": accounts}); err != nil {
		return err
	}
	s.publish(ctx, inv.TenantID, inv.ID)
	return nil
}

// Result is how the latest sign-in through a link ended, for its done page.
type Result struct {
	// Status is ConnectInviteConnected, or ConnectInviteEventAlreadyConnected
	// when every page the sign-in reached was connected before.
	Status        string
	WorkspaceName string
	Platform      string
	// Accounts are how the accounts looked: the one the link connected, or
	// the ones that were already connected.
	Accounts []models.ConnectInviteAccount
	// Account is the connected account once the sync has mirrored it; nil
	// until then, and for already_connected.
	Account *models.SocialAccount
}

// Result tells the done page how the latest sign-in through the link a token
// opens ended, for resultWindow after it ended. Every other link answers
// ErrUnavailable, as Resolve does.
func (s *Service) Result(ctx context.Context, token string) (context.Context, *Result, error) {
	if token == "" {
		return ctx, nil, ErrUnavailable
	}
	inv, err := s.Invites.GetByHash(ctx, models.HashInvitationToken(token))
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, ErrUnavailable
	}
	if err != nil {
		return ctx, nil, err
	}
	if err := s.checkWorkspace(ctx, inv); err != nil {
		return ctx, nil, err
	}
	ctx = tenantctx.With(ctx, inv.TenantID)
	res, err := s.result(ctx, inv)
	if err != nil {
		return ctx, nil, err
	}
	if t, err := s.Tenants.GetByID(ctx, inv.TenantID); err == nil {
		res.WorkspaceName = t.Name
	}
	res.Platform = inv.Platform
	return ctx, res, nil
}

func (s *Service) result(ctx context.Context, inv *models.ConnectInvite) (*Result, error) {
	now := s.now()
	switch inv.Status {
	case models.ConnectInviteConnected:
		if inv.UsedAt == nil || now.Sub(*inv.UsedAt) > resultWindow {
			return nil, ErrUnavailable
		}
		res := &Result{Status: models.ConnectInviteConnected}
		if inv.AccountDisplay != nil {
			res.Accounts = []models.ConnectInviteAccount{*inv.AccountDisplay}
		}
		if inv.SocialAccountID != "" {
			rows, err := s.Accounts.ListByIDs(ctx, []string{inv.SocialAccountID})
			if err != nil {
				return nil, err
			}
			if len(rows) > 0 {
				res.Account = &rows[0]
			}
		}
		return res, nil
	case models.ConnectInviteRevoked:
		return nil, ErrUnavailable
	}
	ev, err := s.Invites.LatestEvent(ctx, inv.TenantID, inv.ID, signInOutcomes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnavailable
	}
	if err != nil {
		return nil, err
	}
	if ev.Type != models.ConnectInviteEventAlreadyConnected || now.Sub(ev.CreatedAt) > resultWindow {
		return nil, ErrUnavailable
	}
	var data struct {
		Accounts []models.ConnectInviteAccount `json:"accounts"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		return nil, err
	}
	return &Result{Status: models.ConnectInviteEventAlreadyConnected, Accounts: data.Accounts}, nil
}

// Load returns one of the workspace's links, for the sign-in callback that
// already knows it from its connect session.
func (s *Service) Load(ctx context.Context, tenantID, id string) (*models.ConnectInvite, error) {
	return s.load(ctx, tenantID, id)
}

// Preview is what a link's page shows about who sent it.
type Preview struct {
	WorkspaceName string
	SenderName    string
	// ReconnectAccount is the account a reconnect link renews; nil for a new
	// connect or when the account is gone.
	ReconnectAccount *models.SocialAccount
}

// Preview names the workspace and the sender of a resolved link. ctx is the
// one Resolve returned.
func (s *Service) Preview(ctx context.Context, inv *models.ConnectInvite) (*Preview, error) {
	p := &Preview{}
	if t, err := s.Tenants.GetByID(ctx, inv.TenantID); err == nil {
		p.WorkspaceName = t.Name
	}
	if s.Users != nil {
		if u, err := s.Users.GetByID(ctx, inv.CreatedBy); err == nil {
			p.SenderName = u.Name
		}
	}
	if inv.ReconnectAccountID != "" {
		rows, err := s.Accounts.ListByIDs(ctx, []string{inv.ReconnectAccountID})
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 && rows[0].DeletedAt == nil {
			p.ReconnectAccount = &rows[0]
		}
	}
	return p, nil
}

// MarkOpened records the first time the link's page was opened. The page
// calls it once it has rendered, so a chat app fetching the link for a
// preview never counts as opening it.
func (s *Service) MarkOpened(ctx context.Context, inv *models.ConnectInvite) error {
	ok, err := s.Invites.MarkOpened(ctx, inv.TenantID, inv.ID, s.now())
	if err != nil || !ok {
		return err
	}
	if err := s.addEventTx(ctx, s.DB, inv, models.ConnectInviteEventOpened, "", nil); err != nil {
		return err
	}
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, nil, "connect_invite.opened", inv)
	return nil
}

// SignInStarted records that the recipient left for the platform's sign-in.
func (s *Service) SignInStarted(ctx context.Context, inv *models.ConnectInvite) error {
	if err := s.MarkOpened(ctx, inv); err != nil {
		return err
	}
	if err := s.addEventTx(ctx, s.DB, inv, models.ConnectInviteEventSignInStarted, "", nil); err != nil {
		return err
	}
	s.publish(ctx, inv.TenantID, inv.ID)
	return nil
}

// Fail records a sign-in that ended in code. The link stays usable.
// The creator hears about a failure the account's owner can fix, at most
// once a day per link.
// The failure commits on its own, with a pending notice when the creator is
// to hear about it; telling them follows (see deliverNotice), so a notice
// that can't be written never costs the failure its record.
func (s *Service) Fail(ctx context.Context, inv *models.ConnectInvite, code string) error {
	var ev *models.ConnectInviteEvent
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		ok, err := s.Invites.MarkFailedTx(ctx, tx, inv.TenantID, inv.ID, code, s.now())
		if err != nil || !ok {
			return err
		}
		tell, err := s.shouldTellFailure(ctx, tx, inv, code)
		if err != nil {
			return err
		}
		e, err := s.newEvent(inv, models.ConnectInviteEventFailed, code, nil)
		if err != nil {
			return err
		}
		e.NoticePending = tell
		if err := s.Invites.AddEventTx(ctx, tx, e); err != nil {
			return err
		}
		ev = e
		return nil
	})
	if err != nil || ev == nil {
		return err
	}
	inv.Status, inv.LastErrorCode = models.ConnectInviteFailed, code
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, nil, "connect_invite.failed", inv)
	if ev.NoticePending {
		s.deliverNoticeNow(ctx, ev)
	}
	return nil
}

// Connected closes the link with the account the platform created during
// sign-in. It closes a revoked or expired link too, because the account
// exists anyway.
func (s *Service) Connected(ctx context.Context, inv *models.ConnectInvite, accountID string, display *models.ConnectInviteAccount) error {
	var ev *models.ConnectInviteEvent
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) (err error) {
		ev, err = s.closeTx(ctx, tx, inv, accountID, display)
		return err
	})
	if err == nil && ev != nil {
		s.announceConnected(ctx, inv, ev)
	}
	return err
}

// ConnectOnce runs pick, which attaches the account the recipient chose, and
// closes the link with it. It runs as an Exclusive step, so a link that is
// connected, revoked or expired by then, or whose workspace was suspended,
// answers ErrUnavailable without running pick, and a link connects at most
// one account.
func (s *Service) ConnectOnce(ctx context.Context, inv *models.ConnectInvite, pick func() (string, *models.ConnectInviteAccount, error)) error {
	var ev *models.ConnectInviteEvent
	err := s.exclusive(ctx, inv, func(ctx context.Context, tx bun.Tx) error {
		accountID, display, err := pick()
		if err != nil {
			return err
		}
		ev, err = s.closeTx(ctx, tx, inv, accountID, display)
		return err
	})
	if err == nil && ev != nil {
		s.announceConnected(ctx, inv, ev)
	}
	return err
}

// closeTx marks the link connected and logs it, with a pending notice for
// its creator. Nothing else rides the transaction: the account exists once
// the platform has it, and its record mustn't depend on telling anyone. It
// returns the event when this call closed the link, else nil.
func (s *Service) closeTx(ctx context.Context, tx bun.Tx, inv *models.ConnectInvite, accountID string, display *models.ConnectInviteAccount) (*models.ConnectInviteEvent, error) {
	ok, err := s.Invites.MarkConnectedTx(ctx, tx, inv.TenantID, inv.ID, accountID, display, s.now())
	if err != nil || !ok {
		return nil, err
	}
	ev, err := s.newEvent(inv, models.ConnectInviteEventConnected, "", map[string]any{"accountId": accountID})
	if err != nil {
		return nil, err
	}
	ev.NoticePending = true
	if err := s.Invites.AddEventTx(ctx, tx, ev); err != nil {
		return nil, err
	}
	inv.Status, inv.SocialAccountID, inv.AccountDisplay = models.ConnectInviteConnected, accountID, display
	return ev, nil
}

// announceConnected follows a committed connect: the owner's open screens,
// the creator's notice, and the link on the account if the sync has it (the
// sync records it otherwise).
func (s *Service) announceConnected(ctx context.Context, inv *models.ConnectInvite, ev *models.ConnectInviteEvent) {
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, nil, "connect_invite.connected", inv)
	s.deliverNoticeNow(ctx, ev)
	if _, err := s.Invites.LinkAccounts(ctx, inv.TenantID); err != nil {
		slog.WarnContext(ctx, "connect invite account not linked", logging.AttrComponent, "connectinvite", logging.AttrError, err)
	}
}

// PageURL is the public page of inv at path ("" for the landing, "/done",
// "/choose") with query.
func (s *Service) PageURL(inv *models.ConnectInvite, path string, query url.Values) (string, error) {
	link, err := s.openLink(inv)
	if err != nil {
		return "", err
	}
	u := link + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u, nil
}

// FirstName is the first word of a name, what a link's page greets its
// recipient by.
func FirstName(name string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(name), " ")
	return first
}
