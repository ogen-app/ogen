package queues

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/activity"
)

// EmailDeps bundles everything the send_email + cleanup_email_logs workers need.
// Constructed once at boot in server.go. A nil Sender means no
// Resend key is wired, so the send job degrades to skipped_disabled rather than
// erroring — mirroring the nil-client pattern used for PDF/Zernio.
type EmailDeps struct {
	Sender       email.Sender
	Templates    repository.EmailTemplateRepository
	Suppressions repository.EmailSuppressionRepository
	Logs         repository.EmailLogRepository
	Users        repository.UserRepository
	// ReportPrefs is rechecked just before a weekly report goes out, so an
	// owner who opts out while the email is queued doesn't get it. nil skips
	// the check.
	ReportPrefs WeeklyReportPrefs
	// Contacts and Topics gate marketing email per contact: an imported
	// contact gets none until they confirm, and an email with a topic goes
	// out only when the topic is on for them. nil skips the gate.
	Contacts repository.EmailContactRepository
	Topics   repository.EmailTopicRepository
	// Journeys decides what a journey email's step does when it comes due
	// and schedules the next one. nil sends journey emails as plain ones.
	Journeys JourneySteps

	// Broadcasts loads the broadcast a broadcast email renders. nil settles
	// broadcast emails unsent.
	Broadcasts BroadcastReader
	// MarketingFrom is the From of broadcasts, on the marketing sending
	// domain; empty uses From. PostalAddress is the sender's address the
	// broadcast footer shows.
	MarketingFrom string
	PostalAddress string

	// Bodies persists the rendered body at send so the operator Emails tab
	// renders it even after the Resend message ages out of retention.
	// nil = bodies not stored; the live Resend fetch still applies.
	Bodies repository.EmailBodyRepository

	// From / ReplyTo are the message envelope; AppBaseURL builds absolute CTA
	// links in rendered mail. LinkBaseURL is the base for public unsubscribe
	// links (must resolve to the API host; CON-155) — set to EMAIL_LINK_BASE_URL
	// or, when unset, AppBaseURL.
	From        string
	ReplyTo     string
	AppBaseURL  string
	LinkBaseURL string

	// LinkSecret resolves the HMAC key that signs unsubscribe links, per call
	// (so a rotation takes effect with no restart). A read error is transient;
	// an empty value means marketing mail can't build an unsubscribe link.
	LinkSecret func(ctx context.Context) (string, error)

	// Retention is the cleanup_email_logs window; 0 disables the sweep.
	Retention time.Duration

	// ActivityRecorder emits CON-125 email-category activity events into
	// tenant_activity_events — one per terminal send outcome (sent / failed /
	// skipped), mirroring the email_logs row. nil = no-op (analytics disabled).
	ActivityRecorder *activity.Recorder
}

// WeeklyReportPrefs reads a membership's weekly-report opt-out.
type WeeklyReportPrefs interface {
	OptedOut(ctx context.Context, userID string) (bool, error)
}

// weeklyReportUnsubscribeURL builds the link that turns off the weekly report
// for one membership, signed with secret.
func (d EmailDeps) weeklyReportUnsubscribeURL(secret, userID string) string {
	token := email.SignScoped(secret, email.ScopeWeeklyReport, userID, time.Now().UTC())
	base := strings.TrimRight(d.LinkBaseURL, "/")
	return base + "/api/email/weekly-report/unsubscribe?token=" + url.QueryEscape(token)
}

// topicUnsubscribeURL builds the link that turns off one topic for toEmail,
// signed with secret for that topic only. logID names the email the link is
// in; it isn't signed, and only attributes the change.
func (d EmailDeps) topicUnsubscribeURL(secret, toEmail, topic, logID string) string {
	token := email.SignScoped(secret, email.TopicScope(topic), repository.NormalizeEmail(toEmail), time.Now().UTC())
	q := url.Values{"token": {token}, "topic": {topic}}
	if logID != "" {
		q.Set("e", logID)
	}
	base := strings.TrimRight(d.LinkBaseURL, "/")
	return base + "/api/email/unsubscribe?" + q.Encode()
}

// preferencesURL builds the link to the hosted preferences page for toEmail,
// signed with secret.
func (d EmailDeps) preferencesURL(secret, toEmail string) string {
	token := email.SignUnsubscribe(secret, repository.NormalizeEmail(toEmail), time.Now().UTC())
	base := strings.TrimRight(d.LinkBaseURL, "/")
	return base + "/api/email/preferences?token=" + url.QueryEscape(token)
}

// unsubscribeURL builds the absolute one-click unsubscribe link for toEmail,
// signed with secret. The address is normalised so the token round-trips
// exactly what the suppression list keys on.
func (d EmailDeps) unsubscribeURL(secret, toEmail string) string {
	token := email.SignUnsubscribe(secret, repository.NormalizeEmail(toEmail), time.Now().UTC())
	base := strings.TrimRight(d.LinkBaseURL, "/")
	return base + "/api/email/unsubscribe?token=" + url.QueryEscape(token)
}
