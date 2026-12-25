package connectinvite

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// This file holds the side of a link that its recipient uses, without an Ogen
// login: the link's token is the only credential.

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
	status, err := s.Tenants.GetStatus(ctx, inv.TenantID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != models.TenantStatusActive) {
		return ErrUnavailable
	}
	return err
}

// Exclusive runs fn while holding the link, so one sign-in step changes it at
// a time. The link is checked again once held: one that can no longer be
// used answers ErrUnavailable without running fn.
func (s *Service) Exclusive(ctx context.Context, inv *models.ConnectInvite, fn func(ctx context.Context) error) error {
	return s.exclusive(ctx, inv, func(ctx context.Context, _ bun.Tx) error { return fn(ctx) })
}

func (s *Service) exclusive(ctx context.Context, inv *models.ConnectInvite, fn func(ctx context.Context, tx bun.Tx) error) error {
	return s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		cur, err := s.Invites.LockTx(ctx, tx, inv.TenantID, inv.ID)
		if err != nil {
			return err
		}
		if err := s.checkUsable(ctx, cur); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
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
func (s *Service) Fail(ctx context.Context, inv *models.ConnectInvite, code string) error {
	ok, err := s.Invites.MarkFailed(ctx, inv.TenantID, inv.ID, code, s.now())
	if err != nil || !ok {
		return err
	}
	if err := s.addEventTx(ctx, s.DB, inv, models.ConnectInviteEventFailed, code, nil); err != nil {
		return err
	}
	inv.Status, inv.LastErrorCode = models.ConnectInviteFailed, code
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, nil, "connect_invite.failed", inv)
	return nil
}

// Connected closes the link with the account the platform created during
// sign-in. It closes a revoked or expired link too, because the account
// exists anyway.
func (s *Service) Connected(ctx context.Context, inv *models.ConnectInvite, accountID string, display *models.ConnectInviteAccount) error {
	var closed bool
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) (err error) {
		closed, err = s.closeTx(ctx, tx, inv, accountID, display)
		return err
	})
	if err == nil && closed {
		s.announceConnected(ctx, inv)
	}
	return err
}

// ConnectOnce runs pick, which attaches the account the recipient chose, and
// closes the link with it. It runs as an Exclusive step, so a link that is
// connected, revoked or expired by then, or whose workspace was suspended,
// answers ErrUnavailable without running pick, and a link connects at most
// one account.
func (s *Service) ConnectOnce(ctx context.Context, inv *models.ConnectInvite, pick func() (string, *models.ConnectInviteAccount, error)) error {
	var closed bool
	err := s.exclusive(ctx, inv, func(ctx context.Context, tx bun.Tx) error {
		accountID, display, err := pick()
		if err != nil {
			return err
		}
		closed, err = s.closeTx(ctx, tx, inv, accountID, display)
		return err
	})
	if err == nil && closed {
		s.announceConnected(ctx, inv)
	}
	return err
}

// closeTx marks the link connected. It reports whether this call closed it.
func (s *Service) closeTx(ctx context.Context, tx bun.Tx, inv *models.ConnectInvite, accountID string, display *models.ConnectInviteAccount) (bool, error) {
	ok, err := s.Invites.MarkConnectedTx(ctx, tx, inv.TenantID, inv.ID, accountID, display, s.now())
	if err != nil || !ok {
		return false, err
	}
	if err := s.addEventTx(ctx, tx, inv, models.ConnectInviteEventConnected, "", map[string]any{"accountId": accountID}); err != nil {
		return false, err
	}
	inv.Status, inv.SocialAccountID, inv.AccountDisplay = models.ConnectInviteConnected, accountID, display
	return true, nil
}

// announceConnected tells the owner's screens a link connected.
func (s *Service) announceConnected(ctx context.Context, inv *models.ConnectInvite) {
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, nil, "connect_invite.connected", inv)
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
