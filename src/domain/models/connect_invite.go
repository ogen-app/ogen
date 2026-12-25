package models

import (
	"encoding/json"
	"time"

	"github.com/uptrace/bun"
)

// Connect-link statuses. Expired is not stored: a link that isn't closed is
// expired once ExpiresAt has passed (EffectiveStatus). Failed is not terminal;
// the link can be tried again until it expires.
const (
	ConnectInvitePending   = "pending"
	ConnectInviteOpened    = "opened"
	ConnectInviteConnected = "connected"
	ConnectInviteFailed    = "failed"
	ConnectInviteRevoked   = "revoked"
	ConnectInviteExpired   = "expired"
)

// What a connect link does: add a new account, or renew one the workspace
// already has.
const (
	ConnectInviteKindConnect   = "connect"
	ConnectInviteKindReconnect = "reconnect"
)

// Connect-link email states: sent to the recipient, or bounced.
const (
	ConnectInviteEmailSent    = "sent"
	ConnectInviteEmailBounced = "bounced"
)

// ConnectInviteNoteMax is the longest note, in characters, a link may carry.
const ConnectInviteNoteMax = 500

// Connect-link event types, the link's details timeline.
const (
	ConnectInviteEventCreated       = "created"
	ConnectInviteEventEmailed       = "emailed"
	ConnectInviteEventEmailBounced  = "email_bounced"
	ConnectInviteEventOpened        = "opened"
	ConnectInviteEventSignInStarted = "sign_in_started"
	ConnectInviteEventFailed        = "failed"
	ConnectInviteEventConnected     = "connected"
	ConnectInviteEventRevoked       = "revoked"
	ConnectInviteEventExtended      = "extended"
	// ConnectInviteEventAlreadyConnected is a sign-in whose every page the
	// workspace had already; the link stays open.
	ConnectInviteEventAlreadyConnected = "already_connected"
)

// ConnectInvite is a link a workspace owner sends so whoever owns a social
// account connects it, or reconnects ReconnectAccountID, without an Ogen
// login. Only the token's hash is looked up; TokenSealed is an
// envelope-encrypted copy so the owner can copy the link again.
//
// Not TenantScoped: the public pages find the link by its hash before a tenant
// is known and scope to TenantID from the row, so owner queries filter on
// TenantID themselves.
type ConnectInvite struct {
	bun.BaseModel `bun:"table:connect_invites,alias:ci" swaggerignore:"true"`

	ID                 string                `bun:"id,pk"                                        json:"id"`
	TenantID           string                `bun:"tenant_id,notnull"                            json:"-"`
	Platform           string                `bun:"platform,notnull"                             json:"platform"`
	ReconnectAccountID string                `bun:"reconnect_account_id,nullzero"                json:"reconnect_account_id,omitempty"`
	TokenHash          string                `bun:"token_hash,notnull"                           json:"-"`
	TokenSealed        []byte                `bun:"token_sealed,notnull"                         json:"-"`
	RecipientName      string                `bun:"recipient_name,notnull"                       json:"recipient_name"`
	RecipientEmail     string                `bun:"recipient_email,notnull"                      json:"recipient_email"`
	Note               string                `bun:"note,notnull"                                 json:"note"`
	CreatedBy          string                `bun:"created_by,notnull"                           json:"created_by"`
	Status             string                `bun:"status,notnull"                               json:"status"`
	LastErrorCode      string                `bun:"last_error_code,notnull"                      json:"last_error_code"`
	ExpiresAt          time.Time             `bun:"expires_at,notnull"                           json:"expires_at"`
	OpenedAt           *time.Time            `bun:"opened_at"                                    json:"opened_at,omitempty"`
	UsedAt             *time.Time            `bun:"used_at"                                      json:"used_at,omitempty"`
	RevokedAt          *time.Time            `bun:"revoked_at"                                   json:"revoked_at,omitempty"`
	DismissedAt        *time.Time            `bun:"dismissed_at"                                 json:"-"`
	ExpiredNotifiedAt  *time.Time            `bun:"expired_notified_at"                          json:"-"`
	SocialAccountID    string                `bun:"social_account_id,nullzero"                   json:"social_account_id,omitempty"`
	AccountDisplay     *ConnectInviteAccount `bun:"account_display,type:jsonb,nullzero"          json:"account_display,omitempty"`
	EmailSentCount     int                   `bun:"email_sent_count,notnull"                     json:"-"`
	EmailStatus        string                `bun:"email_status,notnull"                         json:"email_status"`
	CreatedAt          time.Time             `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt          time.Time             `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// ConnectInviteAccount is how the account a link connected looked when it
// connected: what the platform reported for the picked page or profile.
type ConnectInviteAccount struct {
	Name      string `json:"name"`
	Username  string `json:"username,omitempty"`
	AvatarURL string `json:"avatarUrl,omitempty"`
}

// Kind says whether the link adds an account or renews one.
func (i *ConnectInvite) Kind() string {
	if i.ReconnectAccountID != "" {
		return ConnectInviteKindReconnect
	}
	return ConnectInviteKindConnect
}

// Closed reports whether the link can never be used again: it connected an
// account or was revoked.
func (i *ConnectInvite) Closed() bool {
	return i.Status == ConnectInviteConnected || i.Status == ConnectInviteRevoked
}

// Usable reports whether the link can still be started at now.
func (i *ConnectInvite) Usable(now time.Time) bool {
	return !i.Closed() && now.Before(i.ExpiresAt)
}

// EffectiveStatus is the stored status, or expired for a link that isn't
// closed and has run out.
func (i *ConnectInvite) EffectiveStatus(now time.Time) string {
	if !i.Closed() && !now.Before(i.ExpiresAt) {
		return ConnectInviteExpired
	}
	return i.Status
}

// ConnectInviteEvent is one entry in a connect link's timeline. Code carries
// the error code of a failure; Data any detail the event has.
type ConnectInviteEvent struct {
	bun.BaseModel `bun:"table:connect_invite_events,alias:cie" swaggerignore:"true"`

	ID        string          `bun:"id,pk"                                        json:"id"`
	InviteID  string          `bun:"invite_id,notnull"                            json:"-"`
	TenantID  string          `bun:"tenant_id,notnull"                            json:"-"`
	Type      string          `bun:"type,notnull"                                 json:"type"`
	Code      string          `bun:"code,notnull"                                 json:"code,omitempty"`
	Data      json.RawMessage `bun:"data,type:jsonb,nullzero"                     json:"data,omitempty" swaggertype:"object"`
	CreatedAt time.Time       `bun:"created_at,notnull,default:current_timestamp" json:"createdAt"`
	// NoticePending marks an outcome the link's creator still has to be told
	// about; telling them clears it.
	NoticePending bool `bun:"notice_pending,notnull" json:"-"`
}

// ConnectInviteResultEmail tells a link's creator how it went: TemplateKey
// is the connected or failed template, Key deduplicates the send.
type ConnectInviteResultEmail struct {
	TemplateKey   string
	Key           string
	TenantID      string
	CreatorID     string
	Platform      string // display label
	RecipientName string
	AccountName   string
	Reason        string // why a sign-in failed, as a sentence
	ExpiresAt     string // formatted date
	DetailsURL    string
}

// ConnectInviteEmail is the email that sends a connect link to its
// recipient. Send counts the link's emails, so a resend is a new email.
type ConnectInviteEmail struct {
	TenantID      string
	InviteID      string
	Send          int
	ToEmail       string
	ToName        string
	SenderName    string
	SenderEmail   string
	WorkspaceName string
	Platform      string // display label, e.g. LinkedIn
	AccountName   string // the account to reconnect; empty for a new connect
	Note          string
	ConnectURL    string
	ExpiresAt     string // formatted date
}
