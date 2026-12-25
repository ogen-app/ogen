package connectinvite

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// This file tells a link's creator how it went: an in-app notification and an
// email when it connects, when a sign-in fails for a reason the account's
// owner can fix, and (notification only) when it expires unused.

// Notification types a link's creator gets.
const (
	NotifyConnected = "connect_invite.connected"
	NotifyFailed    = "connect_invite.failed"
	NotifyExpired   = "connect_invite.expired"
)

// failureReasons are the failures the account's owner can fix, so the
// creator hears about them, worded to finish "…, but <reason>".
var failureReasons = map[string]string{
	"permission":    "the platform didn't give Ogen access to a page or profile it can post to",
	"no_targets":    "the account doesn't manage a page or profile Ogen can post to",
	"wrong_account": "they signed in as a different account than the one to reconnect",
}

// sweepBatch bounds one pass of the expiry sweep's query.
const sweepBatch = 100

// ResultEmailer queues the emails that tell a link's creator how it went.
// *queues.Enqueuer implements it.
type ResultEmailer interface {
	EnqueueConnectInviteResultEmail(ctx context.Context, m models.ConnectInviteResultEmail) error
}

// fixableCodes lists failureReasons' codes.
func fixableCodes() []string {
	codes := make([]string, 0, len(failureReasons))
	for c := range failureReasons {
		codes = append(codes, c)
	}
	slices.Sort(codes)
	return codes
}

// shouldTellFailure reports whether a failure with code is one the creator
// hears about: one the account's owner can fix, and the link's first such
// failure today. Call it before the failure is logged.
func (s *Service) shouldTellFailure(ctx context.Context, inv *models.ConnectInvite, code string) (bool, error) {
	if _, ok := failureReasons[code]; !ok {
		return false, nil
	}
	y, m, d := s.now().UTC().Date()
	told, err := s.Invites.HasFailureSince(ctx, inv.TenantID, inv.ID, fixableCodes(), time.Date(y, m, d, 0, 0, 0, 0, time.UTC))
	return !told, err
}

// tellConnected notifies and emails the creator that the link connected an
// account, and records the link on the account if the sync has it.
// Best-effort: the link already closed.
func (s *Service) tellConnected(ctx context.Context, inv *models.ConnectInvite) {
	if _, err := s.Invites.LinkAccounts(ctx, inv.TenantID); err != nil {
		slog.WarnContext(ctx, "connect invite account not linked", logging.AttrComponent, "connectinvite", logging.AttrError, err)
	}
	account := s.connectedName(ctx, inv)
	body := fmt.Sprintf("%s connected %s through your link.", whoOf(inv), onPlatform(account, inv.Platform))
	s.notify(ctx, inv, notify.Spec{
		Level: models.NotificationLevelSuccess, Type: NotifyConnected, Title: "Account connected", Body: body,
		DedupeKey: "ci:" + inv.ID + ":connected",
	})
	s.email(ctx, inv, models.ConnectInviteResultEmail{
		TemplateKey: templates.KeyConnectInviteConnected,
		Key:         "connect_invite_connected:" + inv.ID,
		AccountName: account,
	})
}

// tellFailed notifies and emails the creator that a sign-in through the link
// failed with code, a failure the account's owner can fix.
func (s *Service) tellFailed(ctx context.Context, inv *models.ConnectInvite, code string) {
	reason := failureReasons[code]
	day := s.now().UTC().Format(time.DateOnly)
	body := fmt.Sprintf("%s couldn't connect %s: %s.", whoOf(inv), PlatformLabel(inv.Platform), reason)
	s.notify(ctx, inv, notify.Spec{
		Level: models.NotificationLevelWarning, Type: NotifyFailed, Title: "Connect link didn't work", Body: body,
		DedupeKey: "ci:" + inv.ID + ":failed:" + day, Data: map[string]any{"code": code},
	})
	accountName, err := s.reconnectName(ctx, inv)
	if err != nil {
		slog.WarnContext(ctx, "connect invite account name not read", logging.AttrComponent, "connectinvite", logging.AttrError, err)
	}
	s.email(ctx, inv, models.ConnectInviteResultEmail{
		TemplateKey: templates.KeyConnectInviteFailed,
		Key:         "connect_invite_failed:" + inv.ID + ":" + day,
		AccountName: accountName,
		Reason:      reason,
	})
}

// Sweep tells each link's creator once that it expired without connecting.
// It runs across tenants.
func (s *Service) Sweep(ctx context.Context) error {
	ctx = tenantctx.WithSystem(ctx)
	now := s.now()
	for {
		invs, err := s.Invites.ListExpiredToNotify(ctx, now, sweepBatch)
		if err != nil {
			return err
		}
		for i := range invs {
			inv := &invs[i]
			ok, err := s.Invites.MarkExpiredNotified(ctx, inv.ID, now)
			if err != nil {
				return err
			}
			if ok {
				s.notify(tenantctx.With(ctx, inv.TenantID), inv, notify.Spec{
					Level: models.NotificationLevelInfo, Type: NotifyExpired, Title: "Connect link expired",
					Body:      fmt.Sprintf("Your %s link%s expired before it was used.", PlatformLabel(inv.Platform), forWhom(inv)),
					DedupeKey: "ci:" + inv.ID + ":expired",
				})
			}
		}
		if len(invs) < sweepBatch {
			return nil
		}
	}
}

// EmailBounced records that the email sending a link to its recipient
// bounced, so the owner sees it in the link's list and timeline.
func (s *Service) EmailBounced(ctx context.Context, tenantID, inviteID string) error {
	inv, err := s.load(ctx, tenantID, inviteID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	ok, err := s.Invites.MarkEmailBounced(ctx, tenantID, inviteID, s.now())
	if err != nil || !ok {
		return err
	}
	if err := s.addEventTx(ctx, s.DB, inv, models.ConnectInviteEventEmailBounced, "", nil); err != nil {
		return err
	}
	s.publish(ctx, tenantID, inviteID)
	return nil
}

// LinkAccounts records on the accounts of ctx's tenant the connect link that
// connected each. The account sync calls it once it has saved the tenant's
// accounts, since a link may close before its account is mirrored.
func (s *Service) LinkAccounts(ctx context.Context) error {
	tenantID, ok := tenantctx.From(ctx)
	if !ok {
		return nil
	}
	_, err := s.Invites.LinkAccounts(ctx, tenantID)
	return err
}

// notify drops a notification about inv for its creator. ctx must carry
// inv's tenant.
func (s *Service) notify(ctx context.Context, inv *models.ConnectInvite, spec notify.Spec) {
	spec.EntityType = "connect_invite"
	spec.EntityID = inv.ID
	spec.ActionURL = "/workspace-settings?link=" + inv.ID
	if spec.Data == nil {
		spec.Data = map[string]any{}
	}
	spec.Data["platform"] = inv.Platform
	if err := s.Notify.Emit(ctx, inv.CreatedBy, spec); err != nil {
		slog.WarnContext(ctx, "connect invite notification failed", logging.AttrComponent, "connectinvite", "type", spec.Type, logging.AttrError, err)
	}
}

// email queues a result email about inv to its creator.
func (s *Service) email(ctx context.Context, inv *models.ConnectInvite, m models.ConnectInviteResultEmail) {
	if s.Results == nil {
		return
	}
	m.TenantID, m.CreatorID = inv.TenantID, inv.CreatedBy
	m.Platform = PlatformLabel(inv.Platform)
	m.RecipientName = inv.RecipientName
	m.ExpiresAt = inv.ExpiresAt.UTC().Format("2 January 2006")
	m.DetailsURL = strings.TrimRight(s.AppBaseURL, "/") + "/workspace-settings?link=" + inv.ID
	if err := s.Results.EnqueueConnectInviteResultEmail(ctx, m); err != nil {
		slog.WarnContext(ctx, "connect invite result email not queued", logging.AttrComponent, "connectinvite", "template", m.TemplateKey, logging.AttrError, err)
	}
}

// connectedName names the account a link connected: how it looked when it
// connected, or the account a reconnect link renewed.
func (s *Service) connectedName(ctx context.Context, inv *models.ConnectInvite) string {
	if d := inv.AccountDisplay; d != nil && d.Name != "" {
		return d.Name
	}
	name, _ := s.reconnectName(ctx, inv)
	return name
}

// whoOf names a link's recipient to its creator.
func whoOf(inv *models.ConnectInvite) string {
	if inv.RecipientName != "" {
		return inv.RecipientName
	}
	return "The account's owner"
}

// forWhom is " for <recipient>", or empty for an unnamed recipient.
func forWhom(inv *models.ConnectInvite) string {
	if inv.RecipientName != "" {
		return " for " + inv.RecipientName
	}
	return ""
}

// onPlatform is "<account> on <Platform>", or the platform alone.
func onPlatform(account, platform string) string {
	if account == "" {
		return PlatformLabel(platform)
	}
	return account + " on " + PlatformLabel(platform)
}
