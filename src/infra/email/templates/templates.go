package templates

import (
	"context"
	"embed"
	"fmt"

	"github.com/ogen-app/ogen/src/domain/connhealth"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// Template keys. Each maps to a typed data struct + a defaults/<key>.{html,txt}.tmpl
// pair embedded below. verify_email is reserved for its follow-up consumer issue
// and is intentionally not seeded here; password_reset is seeded
// by its consumer.
const (
	KeyWelcome            = "welcome"
	KeyPasswordReset      = "password_reset"
	KeyInvitation         = "invitation"
	KeyDripDay2           = "drip_day2"
	KeyDripDay5           = "drip_day5"
	KeyDripDay7           = "drip_day7"
	KeyConnectionExpiring = "connection_expiring"
	KeyNewDeviceLogin     = "new_device_login"
	KeyGoogleLinked       = "google_linked"
	// KeyTenantInvite is the tester invite: a link that signs the recipient up
	// with a new complimentary workspace.
	KeyTenantInvite = "tenant_invite"
	// Billing notices to workspace owners: a failed renewal payment, and the
	// sandbox-to-live cutover asking them to check out again.
	KeyBillingPaymentFailed   = "billing_payment_failed"
	KeyBillingReentryRequired = "billing_reentry_required"
	// KeyAdminTenantRegistered is the internal operator notification sent to
	// admins when a new tenant registers. Unlike the templates above it
	// is not customer-facing, so it is hand-authored rather than Maizzle-compiled.
	KeyAdminTenantRegistered = "admin_tenant_registered"
	// KeyWeeklyReport is the Monday report to workspace owners. Its body
	// ranges over Data.Report, the stored report snapshot.
	KeyWeeklyReport = "weekly_report"
	// KeyFeedbackStatus tells a tester their feedback was fixed, shipped,
	// answered, thanked for or not planned. Its body ranges over
	// Data.Feedback.Items.
	KeyFeedbackStatus = "feedback_status"
	// KeyFeedbackReply tells a tester the Ogen team replied and they haven't
	// opened it in a day. Its body ranges over Data.Feedback.Items.
	KeyFeedbackReply = "feedback_reply"
	// KeyConnectInvite sends a connect link to whoever owns a social
	// account, on behalf of the workspace owner who created it.
	KeyConnectInvite = "connect_invite"
	// KeyConnectInviteConnected / KeyConnectInviteFailed tell a link's creator
	// it connected an account, or that a sign-in through it failed for a
	// reason the account's owner can fix.
	KeyConnectInviteConnected = "connect_invite_connected"
	KeyConnectInviteFailed    = "connect_invite_failed"
	// KeyContactConfirm asks an imported marketing contact to confirm they
	// want email; they get none until they click Data.ConfirmURL.
	KeyContactConfirm = "contact_confirm"
	// KeyBroadcast is a marketing broadcast's email. It has no template row:
	// the broadcast's own document is rendered into BroadcastLayout.
	KeyBroadcast = "broadcast"
)

// Connection-expiry notification stages. The connection_expiring
// template branches on Data.Stage: a heads-up before the token lapses, and an
// action-required notice once it has (or Zernio flags a reconnect).
const (
	StageExpiringSoon   = connhealth.StageExpiringSoon
	StageActionRequired = connhealth.StageActionRequired
)

// Data is the context passed to every default template. Transactional
// templates (e.g. welcome) simply ignore UnsubscribeURL, which is set only for
// marketing mail. A future template needing bespoke fields can introduce its
// own struct + rendering path.
type Data struct {
	Name           string
	WorkspaceName  string
	AppURL         string
	UnsubscribeURL string
	// ResetURL is the one-time password-reset link. Set only for the
	// password_reset template; empty and ignored for every other.
	ResetURL string
	// ConfirmURL confirms an imported contact. Set only for contact_confirm.
	ConfirmURL string
	// InviteURL / InviterName / Role feed the invitation template: the
	// single-use accept link, who sent it, and the role the invitee will hold.
	// Empty and ignored for every other template.
	InviteURL   string
	InviterName string
	Role        string
	// Platform / AccountName / Stage / ExpiresAt / ExpiresIn / ReconnectURL feed
	// the connection_expiring template. Platform is the display label
	// (e.g. "LinkedIn"); AccountName the account's handle/name; Stage one of
	// StageExpiringSoon / StageActionRequired; ExpiresAt / ExpiresIn the formatted
	// expiry (both empty when Zernio can't date it); ReconnectURL the app deep
	// link that mints a fresh connect link. Empty and ignored for every other
	// template.
	Platform     string
	AccountName  string
	Stage        string
	ExpiresAt    string
	ExpiresIn    string
	ReconnectURL string
	// TenantID / TenantSlug / OwnerName / OwnerEmail / Tier / Status /
	// RegisteredAt / TenantURL feed the admin_tenant_registered operator
	// notification: the newly-registered tenant's details plus a deep
	// link into Harbor. WorkspaceName carries the tenant name; the recipient is an
	// operator, not a tenant user, so Name is unset. Empty and ignored for every
	// other template.
	TenantID     string
	TenantSlug   string
	OwnerName    string
	OwnerEmail   string
	Tier         string
	Status       string
	RegisteredAt string
	TenantURL    string
	// LoginTime / DeviceLabel / IPAddress / Location / SecureURL / MaskedEmail
	// feed the new_device_login alert: when and from where the sign-in came,
	// the single-use "This wasn't me" link, and the account address with its
	// local part masked. Location is empty when it can't be resolved, and the
	// template drops that row. Empty and ignored for every other template.
	LoginTime   string
	DeviceLabel string
	IPAddress   string
	Location    string
	SecureURL   string
	MaskedEmail string
	// LoginMethod names the provider a new-device sign-in went through
	// ("Google"); empty for a password sign-in, and the template drops the row.
	LoginMethod string
	// GoogleEmail / PasswordCleared feed the google_linked notice: the Google
	// address now signing in to the account, and whether linking removed the
	// account's password. Empty and ignored for every other template.
	GoogleEmail     string
	PasswordCleared bool
	// Report is the weekly_report template's whole content: every section,
	// already formatted. UnsubscribeURL carries its weekly-report opt-out link.
	// Nil for every other template.
	Report *models.WeeklyReportView
	// Feedback is a feedback email's items, already worded. Nil for every
	// other template.
	Feedback *models.FeedbackEmailView
	// Message is the operator's optional personal note on a tester invite;
	// the tenant_invite template drops its block when empty. InviteURL and
	// ExpiresAt carry the signup link and its expiry date.
	Message string
	// RecipientName / Reason / DetailsURL feed the connect-link result
	// emails to the link's creator: who the link was for, why a sign-in
	// failed, and the link in Settings. Platform, AccountName and ExpiresAt
	// carry the rest.
	RecipientName string
	Reason        string
	DetailsURL    string
	// AskOwnerURL / ConnectedByName feed connection_expiring's second button:
	// the Settings link that sends the account's owner a reconnect link, and
	// who connected the account through a link (empty when unknown).
	AskOwnerURL     string
	ConnectedByName string
}

//go:embed defaults/*.tmpl
var defaultFS embed.FS

// BroadcastLayout is the Maizzle-built broadcast layout (email-templates
// emails/broadcast.vue): the root template plus one partial per block type.
//
//go:embed defaults/broadcast/broadcast.html.tmpl
var BroadcastLayout string

// Runtime-variable descriptions. These document each [[ .Var ]] placeholder;
// they're stored on EmailTemplate.Variables and kept in sync by SeedDefaults.
// Keep them aligned with the Data struct fields.
const (
	varName            = "The recipient's display name (from their user record)."
	varWorkspaceName   = "The recipient's workspace (tenant) name."
	varAppURL          = "Absolute app URL (APP_BASE_URL) for the primary call-to-action link."
	varUnsubscribeURL  = "Signed one-click unsubscribe URL; required in every marketing footer."
	varResetURL        = "The one-time password-reset link; single-use, expires in an hour."
	varInviteURL       = "The one-time invitation-accept link; single-use, expires in 7 days."
	varInviterName     = "Display name of the person who sent the invitation."
	varRole            = "The role the invitee will hold in the workspace (owner or member)."
	varPlatform        = "The social platform's display name (e.g. LinkedIn, Instagram)."
	varAccountName     = "The connected account's display name or handle."
	varStage           = "Notification stage: expiring_soon (heads-up) or action_required (expired or needs reconnecting)."
	varExpiresAt       = "The token's expiry date, formatted (empty when Zernio can't date it)."
	varExpiresIn       = "Human-readable time until expiry, e.g. \"in 6 days\" (empty when undated)."
	varReconnectURL    = "Deep link into the app's accounts screen to reconnect the account."
	varTenantID        = "The newly-registered tenant's unique ID (UUID)."
	varTenantSlug      = "The tenant's auto-generated, URL-safe slug."
	varOwnerName       = "The name the signing-up owner provided at registration."
	varOwnerEmail      = "The email the signing-up owner provided at registration."
	varTier            = "The tenant's assigned tier at registration (default)."
	varStatus          = "The tenant's lifecycle status at registration (active)."
	varRegisteredAt    = "When the tenant registered, formatted (UTC)."
	varTenantURL       = "Deep link to the tenant's detail page in Harbor (empty if HARBOR_BASE_URL is unset)."
	varLoginTime       = "When the sign-in happened, formatted in UTC (e.g. 28 Sep 2026, 14:03 UTC)."
	varDeviceLabel     = "Browser and operating system of the sign-in, e.g. \"Chrome on macOS\"."
	varIPAddress       = "The IP address the sign-in came from."
	varLocation        = "Approximate location of the IP, e.g. \"Kyiv, Ukraine\" (empty when unknown)."
	varSecureURL       = "The single-use \"This wasn't me\" link; expires in 24 hours."
	varMaskedEmail     = "The account's email address with the local part masked, e.g. j***@acme.com."
	varLoginMethod     = "The provider the sign-in went through, e.g. \"Google\" (empty for a password sign-in)."
	varGoogleEmail     = "The Google account's address that can now sign in to this Ogen account."
	varPwdCleared      = "True when linking Google removed the account's previous password."
	varReport          = "The week's report: headline, lede and each section (nil sections are left out). See models.WeeklyReportView."
	varReportUnsub     = "Signed link that turns off the weekly report for this workspace only."
	varTenantInviteURL = "The tester invite's signup link; single-use, bound to the invited address."
	varInviteExpiresAt = "The date the invite link stops working, e.g. 8 November 2026."
	varInviteMessage   = "The Ogen team's optional personal message (empty when none)."
	varRecipientName   = "The name the sender gave for the recipient (empty when none)."
	varConnectURL      = "The connect link; works once, until it expires or is revoked."
	varSenderName      = "Display name of the workspace owner who sent the link."
	varLinkExpiresAt   = "The date the link stops working, e.g. 8 November 2026."
	varLinkNote        = "The sender's optional note (empty when none)."
	varReconnectName   = "The account to reconnect; empty for a link that connects a new account."
	varLinkRecipient   = "Who the link was for, as the sender named them (empty when unnamed)."
	varLinkAccount     = "The account the link connected (connected) or would renew (failed; empty for a new connect)."
	varLinkReason      = "Why the sign-in failed, as a sentence, e.g. \"they signed in as a different account\"."
	varLinkDetailsURL  = "The link in Workspace Settings."
	varAskOwnerURL     = "Settings link that sends the account's owner a link to reconnect it."
	varConnectedBy     = "Who connected the account through a connect link; empty when unknown."
)

// transactionalVars / marketingVars build the per-template variable doc sets.
// Each call returns a fresh map, so specs never share (and can't mutate) state.
func transactionalVars() models.StringMap {
	return models.StringMap{
		"Name":          varName,
		"WorkspaceName": varWorkspaceName,
		"AppURL":        varAppURL,
	}
}

func marketingVars() models.StringMap {
	m := transactionalVars()
	m["UnsubscribeURL"] = varUnsubscribeURL
	return m
}

// passwordResetVars documents the password_reset template's placeholders: the
// standard transactional set plus the one-time ResetURL.
func passwordResetVars() models.StringMap {
	m := transactionalVars()
	m["ResetURL"] = varResetURL
	return m
}

// invitationVars documents the invitation template's placeholders: the
// standard transactional set plus the accept link, inviter, and target role. The
// invitee has no user record yet, so Name is unset — the template greets without
// a name.
func invitationVars() models.StringMap {
	m := transactionalVars()
	m["InviteURL"] = varInviteURL
	m["InviterName"] = varInviterName
	m["Role"] = varRole
	return m
}

// tenantInviteVars documents the tenant_invite template's placeholders. The
// recipient has no account or workspace yet, so Name and WorkspaceName are
// unset.
// contactConfirmVars documents contact_confirm's placeholders. The
// recipient is an imported contact, so Name is whatever the import gave.
func contactConfirmVars() models.StringMap {
	return models.StringMap{
		"Name":       "The contact's name from the import; may be empty.",
		"ConfirmURL": "The link that confirms the contact; until it is clicked they get no marketing email.",
	}
}

func tenantInviteVars() models.StringMap {
	return models.StringMap{
		"AppURL":    varAppURL,
		"InviteURL": varTenantInviteURL,
		"ExpiresAt": varInviteExpiresAt,
		"Message":   varInviteMessage,
	}
}

// connectInviteVars documents the connect_invite template's placeholders. The
// recipient has no Ogen account, so Name is what the sender called them.
func connectInviteVars() models.StringMap {
	return models.StringMap{
		"Name":          varRecipientName,
		"WorkspaceName": varWorkspaceName,
		"InviterName":   varSenderName,
		"Platform":      varPlatform,
		"AccountName":   varReconnectName,
		"Message":       varLinkNote,
		"InviteURL":     varConnectURL,
		"ExpiresAt":     varLinkExpiresAt,
	}
}

const connectInviteSubject = `[[ if .AccountName ]][[ .InviterName ]] asks you to reconnect [[ .AccountName ]] on [[ .Platform ]][[ else ]][[ .InviterName ]] asks you to connect [[ .Platform ]] to [[ .WorkspaceName ]][[ end ]]`

// connectInviteResultVars documents the connect_invite_connected and
// connect_invite_failed placeholders. The recipient is the link's creator.
func connectInviteResultVars() models.StringMap {
	m := transactionalVars()
	m["Platform"] = varPlatform
	m["RecipientName"] = varLinkRecipient
	m["AccountName"] = varLinkAccount
	m["Reason"] = varLinkReason
	m["ExpiresAt"] = varLinkExpiresAt
	m["DetailsURL"] = varLinkDetailsURL
	return m
}

const connectInviteConnectedSubject = `[[ if .RecipientName ]][[ .RecipientName ]] connected[[ else ]]Connected:[[ end ]] [[ if .AccountName ]][[ .AccountName ]] on [[ end ]][[ .Platform ]]`

const connectInviteFailedSubject = `[[ if .RecipientName ]][[ .RecipientName ]] couldn't connect [[ .Platform ]][[ else ]]Your [[ .Platform ]] connect link didn't work[[ end ]]`

// connectionExpiringVars documents the connection_expiring template's
// placeholders: the standard transactional set plus the account /
// platform / stage / expiry details and the reconnect deep link.
func connectionExpiringVars() models.StringMap {
	m := transactionalVars()
	m["Platform"] = varPlatform
	m["AccountName"] = varAccountName
	m["Stage"] = varStage
	m["ExpiresAt"] = varExpiresAt
	m["ExpiresIn"] = varExpiresIn
	m["ReconnectURL"] = varReconnectURL
	m["AskOwnerURL"] = varAskOwnerURL
	m["ConnectedByName"] = varConnectedBy
	return m
}

// newDeviceLoginVars documents the new_device_login security alert's
// placeholders: the standard transactional set plus the sign-in details and the
// secure-account link.
func newDeviceLoginVars() models.StringMap {
	m := transactionalVars()
	m["LoginTime"] = varLoginTime
	m["DeviceLabel"] = varDeviceLabel
	m["IPAddress"] = varIPAddress
	m["Location"] = varLocation
	m["SecureURL"] = varSecureURL
	m["MaskedEmail"] = varMaskedEmail
	m["LoginMethod"] = varLoginMethod
	return m
}

// googleLinkedVars documents the google_linked notice's placeholders: the
// standard transactional set plus the Google address and whether the password
// was removed.
func googleLinkedVars() models.StringMap {
	m := transactionalVars()
	m["GoogleEmail"] = varGoogleEmail
	m["PasswordCleared"] = varPwdCleared
	return m
}

// adminTenantRegisteredVars documents the admin_tenant_registered template's
// placeholders. This is internal operator mail: WorkspaceName carries
// the new tenant's name, the rest are the registration details + Harbor deep
// link. The recipient is an admin, not a tenant user, so Name is unset.
func adminTenantRegisteredVars() models.StringMap {
	return models.StringMap{
		"WorkspaceName": varWorkspaceName,
		"TenantID":      varTenantID,
		"TenantSlug":    varTenantSlug,
		"OwnerName":     varOwnerName,
		"OwnerEmail":    varOwnerEmail,
		"Tier":          varTier,
		"Status":        varStatus,
		"RegisteredAt":  varRegisteredAt,
		"TenantURL":     varTenantURL,
	}
}

// feedbackVars documents the feedback templates' placeholders.
func feedbackVars() models.StringMap {
	m := transactionalVars()
	m["Feedback"] = "The items the email is about: .Items, each with DisplayID, Title, Label, Reason, Message, MessageAuthor and URL."
	return m
}

// feedbackStatusSubject names the one item, or counts several.
const feedbackStatusSubject = `[[ with .Feedback ]][[ if eq (len .Items) 1 ]][[ with index .Items 0 ]][[ .Label ]]: [[ .Title ]][[ end ]][[ else ]]Updates on [[ len .Items ]] of your reports[[ end ]][[ end ]]`

// feedbackReplySubject quotes the one item, or counts several.
const feedbackReplySubject = `[[ with .Feedback ]][[ if eq (len .Items) 1 ]][[ with index .Items 0 ]]The Ogen team replied: [[ .Title ]][[ end ]][[ else ]]The Ogen team replied to [[ len .Items ]] of your reports[[ end ]][[ end ]]`

// weeklyReportVars documents the weekly_report template's placeholders.
func weeklyReportVars() models.StringMap {
	m := transactionalVars()
	m["Report"] = varReport
	m["UnsubscribeURL"] = varReportUnsub
	return m
}

const weeklyReportSubject = `[[ .Report.Workspace ]] · week of [[ .Report.WeekOf ]]: [[ .Report.Headline ]]`

// connectionExpiringSubject branches on Stage (text/template, so a conditional
// is fine) so the same template key carries both the heads-up and the
// action-required subject.
const connectionExpiringSubject = `[[ if eq .Stage "action_required" ]]Action needed: reconnect [[ .AccountName ]] on [[ .Platform ]][[ else ]]Your [[ .Platform ]] connection ([[ .AccountName ]]) expires soon[[ end ]]`

// defaultSpec pairs a key with its kind + subject line + variable docs; the
// bodies are read from the embedded defaults/<key>.{html,txt}.tmpl files.
type defaultSpec struct {
	Key       string
	Kind      models.EmailKind
	Subject   string
	Variables models.StringMap
}

var defaultSpecs = []defaultSpec{
	{KeyWelcome, models.EmailKindTransactional, "Welcome to Ogen, [[ .Name ]]", transactionalVars()},
	{KeyPasswordReset, models.EmailKindTransactional, "Reset your Ogen password", passwordResetVars()},
	{KeyInvitation, models.EmailKindTransactional, "[[ .InviterName ]] invited you to [[ .WorkspaceName ]] on Ogen", invitationVars()},
	{KeyDripDay2, models.EmailKindMarketing, "Getting the most out of Ogen", marketingVars()},
	{KeyDripDay5, models.EmailKindMarketing, "Your content, on autopilot", marketingVars()},
	{KeyDripDay7, models.EmailKindMarketing, "A quick check-in from Ogen", marketingVars()},
	{KeyConnectionExpiring, models.EmailKindTransactional, connectionExpiringSubject, connectionExpiringVars()},
	{KeyNewDeviceLogin, models.EmailKindTransactional, "New sign-in to your Ogen account", newDeviceLoginVars()},
	{KeyGoogleLinked, models.EmailKindTransactional, "Google sign-in is now connected to your Ogen account", googleLinkedVars()},
	{KeyTenantInvite, models.EmailKindTransactional, "You're invited to the Ogen beta", tenantInviteVars()},
	{KeyBillingPaymentFailed, models.EmailKindTransactional, "Your Ogen payment didn't go through", transactionalVars()},
	{KeyBillingReentryRequired, models.EmailKindTransactional, "Please choose your Ogen plan again", transactionalVars()},
	{KeyAdminTenantRegistered, models.EmailKindTransactional, "New tenant registered: [[ .WorkspaceName ]]", adminTenantRegisteredVars()},
	{KeyWeeklyReport, models.EmailKindTransactional, weeklyReportSubject, weeklyReportVars()},
	{KeyFeedbackStatus, models.EmailKindTransactional, feedbackStatusSubject, feedbackVars()},
	{KeyFeedbackReply, models.EmailKindTransactional, feedbackReplySubject, feedbackVars()},
	{KeyConnectInvite, models.EmailKindTransactional, connectInviteSubject, connectInviteVars()},
	{KeyConnectInviteConnected, models.EmailKindTransactional, connectInviteConnectedSubject, connectInviteResultVars()},
	{KeyConnectInviteFailed, models.EmailKindTransactional, connectInviteFailedSubject, connectInviteResultVars()},
	{KeyContactConfirm, models.EmailKindTransactional, "Confirm you'd like emails from Ogen", contactConfirmVars()},
}

// Defaults returns the built-in default templates, reading each body from the
// embedded files. Used by SeedDefaults.
func Defaults() ([]models.EmailTemplate, error) {
	out := make([]models.EmailTemplate, 0, len(defaultSpecs))
	for _, s := range defaultSpecs {
		html, err := defaultFS.ReadFile("defaults/" + s.Key + ".html.tmpl")
		if err != nil {
			return nil, fmt.Errorf("email templates: read %s html: %w", s.Key, err)
		}
		text, err := defaultFS.ReadFile("defaults/" + s.Key + ".txt.tmpl")
		if err != nil {
			return nil, fmt.Errorf("email templates: read %s text: %w", s.Key, err)
		}
		out = append(out, models.EmailTemplate{
			Key:       s.Key,
			Subject:   s.Subject,
			HTML:      string(html),
			Text:      string(text),
			Kind:      s.Kind,
			Variables: s.Variables,
			Version:   1,
		})
	}
	return out, nil
}

// previousDefaults lists, per key, the copy hashes
// (models.EmailTemplateCopyHash) of earlier defaults. SeedDefaults moves a
// stored template still holding one of them to the current default; a copy an
// operator edited never matches, so it stays. Add the outgoing default's hash
// here when changing a default's copy; testdata keeps that copy for the test.
var previousDefaults = map[string][]string{
	// Before the "Ask the account's owner" button.
	KeyConnectionExpiring: {"d0948138f7c123cb6b7e527c77f458d88345355fa643bf19658a0efe137908aa"},
}

// SeedDefaults upserts-if-absent the embedded default templates into the store.
// Idempotent: existing (operator-edited) rows are left
// untouched, so copy edits survive redeploys. Returns the count newly seeded.
func SeedDefaults(ctx context.Context, repo repository.EmailTemplateRepository) (int, error) {
	defs, err := Defaults()
	if err != nil {
		return 0, err
	}
	seeded := 0
	for i := range defs {
		created, err := repo.InsertIfAbsent(ctx, &defs[i])
		if err != nil {
			return seeded, err
		}
		if created {
			seeded++
		} else if _, err := repo.ReplaceDefault(ctx, &defs[i], previousDefaults[defs[i].Key]); err != nil {
			return seeded, err
		}
		// Keep the code-owned variable docs current even for rows seeded before
		// a variable was added; operator-edited copy is left untouched.
		if err := repo.SyncVariables(ctx, defs[i].Key, defs[i].Variables); err != nil {
			return seeded, err
		}
	}
	return seeded, nil
}
