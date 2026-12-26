// Package connectinvite manages connect links: a workspace owner creates a
// link for one platform, or for one account that needs reconnecting, and
// whoever owns the social account uses it without an Ogen login. This file
// holds the owner side: create, list, copy, resend, extend, revoke, dismiss.
package connectinvite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// Link lifetimes an owner may pick, in days, and the default.
var expiryDays = []int{1, 7, 14, 30}

const (
	defaultExpiryDays = 7
	// maxLifetime caps how far from now a link may be extended.
	maxLifetime = 30 * 24 * time.Hour
)

// EventUpdated is the bus type published on entity:connect_invite:<id> after
// every change to a link. Clients refetch the link.
const EventUpdated = "connect_invite.updated"

var (
	ErrNotFound      = errors.New("connect_invite_not_found")
	ErrInvalidExpiry = errors.New("invalid_expiry")
	ErrNoteTooLong   = errors.New("note_too_long")
	// ErrUnavailable: the link is connected or revoked, so there is nothing
	// to copy.
	ErrUnavailable = errors.New("link_unavailable")
	// ErrClosed: the link connected an account or was revoked.
	ErrClosed = errors.New("link_closed")
	// ErrExpired: the link ran out; extend it first.
	ErrExpired = errors.New("link_expired")
	// ErrNoEmail: the link has no recipient address to send to.
	ErrNoEmail = errors.New("no_email")
	// ErrNotDismissable: only revoked or expired links can be dismissed.
	ErrNotDismissable = errors.New("link_not_closed")
)

// PendingExistsError says the recipient already holds a usable link for the
// platform; create again with ReplaceInviteID set to it to revoke it.
type PendingExistsError struct{ InviteID string }

func (e *PendingExistsError) Error() string { return "pending_invite_exists" }

// Sealer seals the token copy kept for "copy link again".
// *envelope.Cipher implements it.
type Sealer interface {
	Seal(plaintext []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// EmailEnqueuer queues the email that sends a link to its recipient, inside
// the transaction that records the send. *queues.Enqueuer implements it.
type EmailEnqueuer interface {
	EnqueueConnectInviteEmailTx(ctx context.Context, tx *sql.Tx, m models.ConnectInviteEmail) error
}

// Service manages connect links.
type Service struct {
	DB       *bun.DB
	Invites  repository.ConnectInviteRepository
	Accounts repository.SocialAccountRepository
	Tenants  repository.TenantRepository
	// Users names a link's sender on its public page; nil leaves it blank.
	Users  repository.UserRepository
	Sealer Sealer
	// AppBaseURL is the SPA origin the public link points at.
	AppBaseURL string
	// Emails sends links to their recipients; nil sends nothing.
	Emails EmailEnqueuer
	// Results emails a link's creator how it went; nil sends nothing.
	Results ResultEmailer
	// Notify drops the creator's in-app notifications; nil drops none.
	Notify *notify.Service
	// Hub announces changes to the owner's open screens; nil disables it.
	Hub      eventhub.Hub
	Activity *activity.Recorder
	// Now is the clock; nil is time.Now in UTC.
	Now func() time.Time
	// LockWait bounds how long a sign-in step waits for a link another step
	// holds; zero is 10 seconds.
	LockWait time.Duration
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// CreateInput is a new link. ReconnectAccount, when set, is an active account
// of the caller's workspace on Platform that the link renews.
type CreateInput struct {
	Platform         string
	ReconnectAccount *models.SocialAccount
	RecipientName    string
	RecipientEmail   string
	Note             string
	// ExpiresInDays is 1, 7, 14 or 30; zero is 7.
	ExpiresInDays int
	// ReplaceInviteID is the link a PendingExistsError named, which the owner
	// agreed to turn off. It is revoked if it is still the recipient's usable
	// link for the platform. If another link has taken its place, Create
	// refuses with a PendingExistsError naming that one, so a link the owner
	// never saw is never revoked. If none is usable any more, nothing is
	// revoked.
	ReplaceInviteID string
}

// Create makes a link on behalf of caller, an owner of the workspace, and
// emails it when the input has an address. It returns the link and its URL.
func (s *Service) Create(ctx context.Context, caller *models.User, in CreateInput) (*models.ConnectInvite, string, error) {
	days := in.ExpiresInDays
	if days == 0 {
		days = defaultExpiryDays
	}
	if !slices.Contains(expiryDays, days) {
		return nil, "", ErrInvalidExpiry
	}
	note := strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(note) > models.ConnectInviteNoteMax {
		return nil, "", ErrNoteTooLong
	}

	token, hash, err := models.NewInvitationToken()
	if err != nil {
		return nil, "", err
	}
	sealed, err := s.Sealer.Seal([]byte(token))
	if err != nil {
		return nil, "", err
	}
	id, err := models.NewID()
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	inv := &models.ConnectInvite{
		ID:             id,
		TenantID:       caller.TenantID,
		Platform:       in.Platform,
		TokenHash:      hash,
		TokenSealed:    sealed,
		RecipientName:  strings.TrimSpace(in.RecipientName),
		RecipientEmail: repository.NormalizeEmail(in.RecipientEmail),
		Note:           note,
		CreatedBy:      caller.ID,
		Status:         models.ConnectInvitePending,
		ExpiresAt:      now.Add(time.Duration(days) * 24 * time.Hour),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	accountName := ""
	if in.ReconnectAccount != nil {
		inv.ReconnectAccountID = in.ReconnectAccount.ID
		accountName = accountLabel(in.ReconnectAccount)
	}
	link := s.linkURL(token)

	var replaced string
	err = s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if replaced, err = s.replacePendingTx(ctx, tx, inv, in.ReplaceInviteID, now); err != nil {
			return err
		}
		if inv.RecipientEmail != "" {
			inv.EmailSentCount = 1
			inv.EmailStatus = models.ConnectInviteEmailSent
		}
		if err := s.Invites.CreateTx(ctx, tx, inv); err != nil {
			return err
		}
		if err := s.addEventTx(ctx, tx, inv, models.ConnectInviteEventCreated, "", nil); err != nil {
			return err
		}
		if inv.RecipientEmail == "" {
			return nil
		}
		return s.emailTx(ctx, tx, inv, caller, link, accountName)
	})
	if err != nil {
		return nil, "", err
	}

	if replaced != "" {
		s.publish(ctx, inv.TenantID, replaced)
	}
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, caller, "connect_invite.created", inv)
	return inv, link, nil
}

// replacePendingTx enforces one usable link per recipient and platform. When
// the recipient's usable link is replaceID, it revokes it and returns its id;
// any other usable link refuses with a PendingExistsError naming it.
func (s *Service) replacePendingTx(ctx context.Context, tx bun.Tx, inv *models.ConnectInvite, replaceID string, now time.Time) (string, error) {
	if inv.RecipientEmail == "" {
		return "", nil
	}
	if err := s.Invites.LockRecipientTx(ctx, tx, inv.TenantID, inv.Platform, inv.RecipientEmail); err != nil {
		return "", err
	}
	prev, err := s.Invites.FindUsableTx(ctx, tx, inv.TenantID, inv.Platform, inv.RecipientEmail, inv.ID, now)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// Under the recipient lock, prev is the link that is live now: one
	// created or replaced since the owner saw the conflict is shown to them,
	// not revoked.
	if prev.ID != replaceID {
		return "", &PendingExistsError{InviteID: prev.ID}
	}
	if _, err := s.Invites.RevokeTx(ctx, tx, inv.TenantID, prev.ID, now); err != nil {
		return "", err
	}
	return prev.ID, s.addEventTx(ctx, tx, prev, models.ConnectInviteEventRevoked, "replaced", map[string]any{"replacedBy": inv.ID})
}

// List returns the workspace's links, newest first. Without all it leaves out
// dismissed links and links closed for more than 30 days.
func (s *Service) List(ctx context.Context, tenantID string, all bool) ([]models.ConnectInvite, error) {
	return s.Invites.List(ctx, tenantID, all, s.now())
}

// Get returns one of the workspace's links with its timeline.
func (s *Service) Get(ctx context.Context, tenantID, id string) (*models.ConnectInvite, []models.ConnectInviteEvent, error) {
	inv, err := s.load(ctx, tenantID, id)
	if err != nil {
		return nil, nil, err
	}
	events, err := s.Invites.ListEvents(ctx, tenantID, id)
	if err != nil {
		return nil, nil, err
	}
	return inv, events, nil
}

// Link returns the URL of a link that can still be used or extended.
func (s *Service) Link(ctx context.Context, tenantID, id string) (string, error) {
	inv, err := s.load(ctx, tenantID, id)
	if err != nil {
		return "", err
	}
	if inv.Closed() {
		return "", ErrUnavailable
	}
	return s.openLink(inv)
}

// Resend emails a usable link to its recipient again.
func (s *Service) Resend(ctx context.Context, caller *models.User, id string) error {
	inv, err := s.load(ctx, caller.TenantID, id)
	if err != nil {
		return err
	}
	switch {
	case inv.RecipientEmail == "":
		return ErrNoEmail
	case inv.Closed():
		return ErrClosed
	case !inv.Usable(s.now()):
		return ErrExpired
	}
	link, err := s.openLink(inv)
	if err != nil {
		return err
	}
	accountName, err := s.reconnectName(ctx, inv)
	if err != nil {
		return err
	}
	err = s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		count, err := s.Invites.MarkEmailedTx(ctx, tx, inv.TenantID, inv.ID)
		if err != nil {
			return err
		}
		inv.EmailSentCount = count
		return s.emailTx(ctx, tx, inv, caller, link, accountName)
	})
	if err != nil {
		return err
	}
	s.publish(ctx, inv.TenantID, inv.ID)
	return nil
}

// Extend moves a link's expiry days later, counted from now or from its
// current expiry when that is later, and never past 30 days from now. An
// expired link becomes usable again, unless its recipient has been sent
// another usable link for the platform since (a PendingExistsError).
func (s *Service) Extend(ctx context.Context, tenantID, id string, days int) (*models.ConnectInvite, error) {
	if days < 1 || days > slices.Max(expiryDays) {
		return nil, ErrInvalidExpiry
	}
	inv, err := s.load(ctx, tenantID, id)
	if err != nil {
		return nil, err
	}
	err = s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The recipient lock comes first, as in Create; the row lock then
		// rereads the link, so concurrent extensions add up.
		if inv.RecipientEmail != "" {
			if err := s.Invites.LockRecipientTx(ctx, tx, tenantID, inv.Platform, inv.RecipientEmail); err != nil {
				return err
			}
		}
		cur, err := s.Invites.LockTx(ctx, tx, tenantID, id)
		if err != nil {
			return err
		}
		if cur.Closed() {
			return ErrClosed
		}
		now := s.now()
		if cur.RecipientEmail != "" && !cur.Usable(now) {
			other, err := s.Invites.FindUsableTx(ctx, tx, tenantID, cur.Platform, cur.RecipientEmail, cur.ID, now)
			if err == nil {
				return &PendingExistsError{InviteID: other.ID}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		expiresAt := extendedExpiry(cur.ExpiresAt, now, days)
		if _, err := s.Invites.ExtendTx(ctx, tx, tenantID, id, expiresAt); err != nil {
			return err
		}
		return s.addEventTx(ctx, tx, cur, models.ConnectInviteEventExtended, "", map[string]any{"expiresAt": expiresAt})
	})
	if err != nil {
		return nil, err
	}
	s.publish(ctx, tenantID, id)
	return s.load(ctx, tenantID, id)
}

// extendedExpiry is days after the later of now and expiresAt, capped at the
// longest lifetime from now.
func extendedExpiry(expiresAt, now time.Time, days int) time.Time {
	from := now
	if expiresAt.After(now) {
		from = expiresAt
	}
	extended := from.Add(time.Duration(days) * 24 * time.Hour)
	if limit := now.Add(maxLifetime); extended.After(limit) {
		return limit
	}
	return extended
}

// Revoke stops a link from being used. Revoking a revoked link returns it
// unchanged; a link that connected can't be revoked.
func (s *Service) Revoke(ctx context.Context, caller *models.User, id string) (*models.ConnectInvite, error) {
	inv, err := s.load(ctx, caller.TenantID, id)
	if err != nil {
		return nil, err
	}
	switch inv.Status {
	case models.ConnectInviteRevoked:
		return inv, nil
	case models.ConnectInviteConnected:
		return nil, ErrClosed
	}
	err = s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		ok, err := s.Invites.RevokeTx(ctx, tx, inv.TenantID, inv.ID, s.now())
		if err != nil {
			return err
		}
		if !ok {
			return ErrClosed
		}
		return s.addEventTx(ctx, tx, inv, models.ConnectInviteEventRevoked, "", nil)
	})
	if err != nil {
		return nil, err
	}
	// A sign-in under way keeps its session: every picker step refuses a
	// revoked link, but on a platform with no selection step the account
	// exists once the sign-in finishes, and the callback records it.
	s.publish(ctx, inv.TenantID, inv.ID)
	s.record(ctx, caller, "connect_invite.revoked", inv)
	return s.load(ctx, inv.TenantID, inv.ID)
}

// Dismiss hides a revoked or expired link from the default list.
func (s *Service) Dismiss(ctx context.Context, tenantID, id string) error {
	if _, err := s.load(ctx, tenantID, id); err != nil {
		return err
	}
	ok, err := s.Invites.Dismiss(ctx, tenantID, id, s.now())
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotDismissable
	}
	s.publish(ctx, tenantID, id)
	return nil
}

func (s *Service) load(ctx context.Context, tenantID, id string) (*models.ConnectInvite, error) {
	inv, err := s.Invites.Get(ctx, tenantID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return inv, err
}

func (s *Service) linkURL(token string) string {
	return strings.TrimRight(s.AppBaseURL, "/") + "/connect/" + token
}

// openLink rebuilds a link's URL from its sealed token.
func (s *Service) openLink(inv *models.ConnectInvite) (string, error) {
	token, err := s.Sealer.Open(inv.TokenSealed)
	if err != nil {
		return "", err
	}
	return s.linkURL(string(token)), nil
}

// reconnectName is the name of the account a reconnect link renews, or empty.
func (s *Service) reconnectName(ctx context.Context, inv *models.ConnectInvite) (string, error) {
	if inv.ReconnectAccountID == "" {
		return "", nil
	}
	rows, err := s.Accounts.ListByIDs(ctx, []string{inv.ReconnectAccountID})
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return accountLabel(&rows[0]), nil
}

// emailTx queues the email of inv's link to its recipient.
func (s *Service) emailTx(ctx context.Context, tx bun.Tx, inv *models.ConnectInvite, sender *models.User, link, accountName string) error {
	if s.Emails == nil {
		return nil
	}
	workspace := ""
	if t, err := s.Tenants.GetByID(ctx, inv.TenantID); err == nil {
		workspace = t.Name
	}
	if err := s.Emails.EnqueueConnectInviteEmailTx(ctx, tx.Tx, models.ConnectInviteEmail{
		TenantID:      inv.TenantID,
		InviteID:      inv.ID,
		Send:          inv.EmailSentCount,
		ToEmail:       inv.RecipientEmail,
		ToName:        inv.RecipientName,
		SenderName:    sender.Name,
		SenderEmail:   sender.Email,
		WorkspaceName: workspace,
		Platform:      PlatformLabel(inv.Platform),
		AccountName:   accountName,
		Note:          inv.Note,
		ConnectURL:    link,
		ExpiresAt:     inv.ExpiresAt.UTC().Format("2 January 2006"),
	}); err != nil {
		return err
	}
	return s.addEventTx(ctx, tx, inv, models.ConnectInviteEventEmailed, "", map[string]any{"send": inv.EmailSentCount})
}

// addEventTx appends an entry to inv's timeline.
func (s *Service) addEventTx(ctx context.Context, db bun.IDB, inv *models.ConnectInvite, typ, code string, data map[string]any) error {
	ev, err := s.newEvent(inv, typ, code, data)
	if err != nil {
		return err
	}
	return s.Invites.AddEventTx(ctx, db, ev)
}

// newEvent builds an entry of inv's timeline.
func (s *Service) newEvent(inv *models.ConnectInvite, typ, code string, data map[string]any) (*models.ConnectInviteEvent, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	ev := &models.ConnectInviteEvent{ID: id, InviteID: inv.ID, TenantID: inv.TenantID, Type: typ, Code: code, CreatedAt: s.now()}
	if data != nil {
		if ev.Data, err = json.Marshal(data); err != nil {
			return nil, err
		}
	}
	return ev, nil
}

// publish tells the workspace's open screens that a link changed.
// Best-effort: the change has committed.
func (s *Service) publish(ctx context.Context, tenantID, inviteID string) {
	if s.Hub == nil {
		return
	}
	evID, err := models.NewID()
	if err != nil {
		return
	}
	if err := s.Hub.Publish(ctx, eventhub.Event{
		ID:       evID,
		Topic:    "entity:connect_invite:" + inviteID,
		Type:     EventUpdated,
		TenantID: tenantID,
		Payload:  map[string]any{"invite_id": inviteID},
	}); err != nil {
		slog.WarnContext(ctx, "connect invite publish failed", logging.AttrComponent, "connectinvite", logging.AttrError, err)
	}
}

func (s *Service) record(ctx context.Context, actor *models.User, typ string, inv *models.ConnectInvite) {
	if actor != nil {
		ctx = logging.WithUserID(ctx, actor.ID)
	}
	s.Activity.Record(ctx, activity.CategoryIntegration, typ,
		activity.WithEntity("connect_invite", inv.ID), activity.WithSource(activity.SourceAPI),
		activity.WithPayload(map[string]any{"platform": inv.Platform, "kind": inv.Kind()}))
}

// PlatformLabel is a Zernio platform id's display name, or the id itself.
func PlatformLabel(platform string) string {
	if p := zernio.LookupSupportedPlatform(platform); p != nil {
		return p.Label
	}
	return platform
}

// accountLabel is how an account is named to people: its display name, or
// its handle.
func accountLabel(a *models.SocialAccount) string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	return a.Username
}
