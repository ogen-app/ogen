package queues

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// templateTopics gives marketing templates sent before senders named a topic
// their topic, so already-scheduled drip steps honour the Tips switch too.
var templateTopics = map[string]string{
	templates.KeyDripDay2: models.TopicTipsOnboarding,
	templates.KeyDripDay5: models.TopicTipsOnboarding,
	templates.KeyDripDay7: models.TopicTipsOnboarding,
}

// emailTopic is the topic a marketing email belongs to: the one the sender
// named, or its template's. Other mail has none.
func emailTopic(t SendEmailTask) string {
	if t.EmailKind != models.EmailKindMarketing {
		return ""
	}
	return cmp.Or(t.Topic, templateTopics[t.TemplateKey])
}

// emailLogID is the email_logs id a send with this idempotency key is
// logged under. It is known before the send, so the email's own links can
// name it, and it comes out the same when river-service reports the outcome.
// A send with no key gets a fresh id when it is logged.
func emailLogID(idempotencyKey string) string {
	if idempotencyKey == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("email_log:" + idempotencyKey))
	return "el" + hex.EncodeToString(sum[:])[:14]
}

// contactGate decides whether a marketing email may go to its contact,
// returning the skip status when it may not: an imported contact who hasn't
// confirmed, or a topic that is off for the contact, archived or unknown. An
// address with no contact row gets the topic defaults. It records the contact
// on log. err is a transient read failure.
func (p *SendEmailProcessor) contactGate(ctx context.Context, t SendEmailTask, toEmail string, log *models.EmailLog) (models.EmailLogStatus, error) {
	if t.EmailKind != models.EmailKindMarketing || p.Deps.Contacts == nil {
		return "", nil
	}
	c, err := p.contactFor(ctx, t.ContactID, toEmail)
	if err != nil {
		return "", err
	}
	if c == nil {
		c = models.DefaultContactFor(toEmail)
	} else {
		log.ContactID = c.ID
		if !c.Confirmed() {
			return models.EmailLogSkippedUnconfirmed, nil
		}
	}
	key := emailTopic(t)
	if key == "" || p.Deps.Topics == nil {
		return "", nil
	}
	topic, err := p.Deps.Topics.Get(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return models.EmailLogSkippedTopicOff, nil
	}
	if err != nil {
		return "", err
	}
	if !c.Subscribed(topic) {
		return models.EmailLogSkippedTopicOff, nil
	}
	return "", nil
}

// contactFor finds the contact by id, falling back to the address. nil means
// the address has no contact.
func (p *SendEmailProcessor) contactFor(ctx context.Context, contactID, toEmail string) (*models.EmailContact, error) {
	if contactID != "" {
		c, err := p.Deps.Contacts.GetByID(ctx, contactID)
		if !errors.Is(err, sql.ErrNoRows) {
			return c, err
		}
	}
	c, err := p.Deps.Contacts.GetByEmail(ctx, toEmail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return c, err
}

// confirmURL builds an imported contact's confirmation link for the address
// it is sent to. "" with no error means it can't be built: no link secret,
// or no contact named.
func (p *SendEmailProcessor) confirmURL(ctx context.Context, contactID, address string) (string, error) {
	if contactID == "" || p.Deps.LinkSecret == nil {
		return "", nil
	}
	secret, err := p.Deps.LinkSecret(ctx)
	if err != nil || secret == "" {
		return "", err
	}
	token := email.SignScoped(secret, email.ScopeContactConfirm, email.ContactConfirmSubject(contactID, address), time.Now().UTC())
	return strings.TrimRight(p.Deps.LinkBaseURL, "/") + "/api/email/confirm?token=" + url.QueryEscape(token), nil
}

// fillContact records the contact on a marketing log row that river-service
// reported, which carries the address but not always the contact.
func (p *SendEmailProcessor) fillContact(ctx context.Context, log *models.EmailLog) {
	if log.Kind != models.EmailKindMarketing || log.ContactID != "" || p.Deps.Contacts == nil {
		return
	}
	c, err := p.contactFor(ctx, "", log.ToEmail)
	if err != nil {
		slog.WarnContext(ctx, "email_log contact lookup failed (best-effort)", logging.AttrComponent, sendEmailComponent, logging.AttrError, err)
		return
	}
	if c != nil {
		log.ContactID = c.ID
	}
}
