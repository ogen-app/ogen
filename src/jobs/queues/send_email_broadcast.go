package queues

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// Vars of a broadcast's test email, which carries no BroadcastID so it is
// never counted: the broadcast it renders, and the contact whose personal
// fields it is filled with (empty uses the test address's own contact).
const (
	VarBroadcastID = "broadcast_id"
	VarAsContactID = "as_contact_id"
)

// VarBroadcastRun is the run a broadcast's email was dispatched in.
const VarBroadcastRun = "broadcast_run"

// prepareBroadcast resolves, gates and renders a broadcast's email. A real
// send goes to its contact's current address; a test send goes to ToEmail
// as transactional mail, so it passes no topic or confirmation gate.
func (p *SendEmailProcessor) prepareBroadcast(ctx context.Context, t SendEmailTask, skipWhenDisabled bool) (*PreparedEmail, error) {
	dep := p.Deps
	id := cmp.Or(t.BroadcastID, t.Vars[VarBroadcastID])
	if id == "" || dep.Broadcasts == nil || dep.Contacts == nil {
		slog.WarnContext(ctx, "send_email skipped: broadcast not wired or not named", logging.AttrComponent, sendEmailComponent)
		return nil, nil
	}
	b, err := dep.Broadcasts.Get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		slog.InfoContext(ctx, "send_email skipped: broadcast gone", logging.AttrComponent, sendEmailComponent, "broadcast_id", id)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	address, personal, ok, err := p.broadcastAddressee(ctx, t)
	if !ok {
		return nil, err
	}
	logBase := emailLogBase(t, address)
	if t.BroadcastID != "" && !broadcastLive(b, t) {
		return nil, p.settle(ctx, logBase, models.EmailLogSkippedStopped, "")
	}
	if skipWhenDisabled && dep.Sender == nil {
		return nil, p.settle(ctx, logBase, models.EmailLogSkippedDisabled, "")
	}
	if settled, err := p.gate(ctx, t, address, &logBase); settled || err != nil {
		return nil, err
	}
	rcpt, err := dep.BroadcastRecipient(ctx, personal)
	if err != nil {
		return nil, err
	}
	out, err := dep.RenderBroadcast(ctx, b, nil, address, rcpt, logBase.ID)
	if errors.Is(err, errNoLinkSecret) || broadcast.IsInvalid(err) {
		slog.WarnContext(ctx, "send_email failed: broadcast render", logging.AttrComponent, sendEmailComponent, "broadcast_id", b.ID, logging.AttrError, err)
		return nil, p.settle(ctx, logBase, models.EmailLogFailed, "render: "+err.Error())
	}
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	if t.EmailKind == models.EmailKindMarketing {
		headers["List-Unsubscribe"] = "<" + out.UnsubscribeURL + ">"
		headers["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
	}
	rendered := templates.Rendered{Subject: b.Subject, HTML: out.HTML, Text: out.Text}
	return &PreparedEmail{
		Message: email.Message{
			From:           FromWithName(cmp.Or(dep.MarketingFrom, dep.From), b.FromName),
			ReplyTo:        cmp.Or(b.ReplyTo, dep.ReplyTo),
			To:             address,
			Subject:        rendered.Subject,
			HTML:           rendered.HTML,
			Text:           rendered.Text,
			Headers:        headers,
			IdempotencyKey: t.IdempotencyKey,
		},
		Rendered: rendered,
		Log:      logBase,
	}, nil
}

// broadcastLive reports whether a broadcast's email may still go: the
// broadcast is sending or sent, in the run the email was dispatched in.
func broadcastLive(b *models.EmailBroadcast, t SendEmailTask) bool {
	if b.Status != models.BroadcastSending && b.Status != models.BroadcastSent {
		return false
	}
	run, ok := t.Vars[VarBroadcastRun]
	return !ok || run == b.OutboxID
}

// broadcastAddressee is where a broadcast email goes and whose personal
// fields fill it: a real send's contact, or a test's address and the contact
// it is filled as (nil for none). ok is false when the caller must return
// err: nil when the contact is gone.
func (p *SendEmailProcessor) broadcastAddressee(ctx context.Context, t SendEmailTask) (address string, personal *models.EmailContact, ok bool, err error) {
	contacts := p.Deps.Contacts
	if t.BroadcastID == "" {
		if t.ToEmail == "" {
			return "", nil, false, nil
		}
		personal, err = p.contactFor(ctx, t.Vars[VarAsContactID], t.ToEmail)
		return t.ToEmail, personal, err == nil, err
	}
	c, err := contacts.GetByID(ctx, t.ContactID)
	if errors.Is(err, sql.ErrNoRows) {
		// Logged with no address all the same, so the broadcast's count of
		// settled emails reaches its dispatched count.
		// The row names no contact: the one deleted can't be referenced.
		gone := emailLogBase(t, "")
		gone.ContactID = ""
		_ = p.settle(ctx, gone, models.EmailLogFailed, "the contact was deleted before the email was sent")
		slog.InfoContext(ctx, "send_email skipped: contact gone", logging.AttrComponent, sendEmailComponent, "broadcast_id", t.BroadcastID)
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	return c.Email, c, true, nil
}

// errNoLinkSecret is a broadcast that can't be sent because nothing signs
// its footer's links.
var errNoLinkSecret = errors.New("no link secret for the unsubscribe link")

// BroadcastEmail is a broadcast rendered for one address, and the topic
// unsubscribe link its headers carry.
type BroadcastEmail struct {
	broadcast.Rendered
	UnsubscribeURL string
}

// BroadcastRecipient is what fills a contact's personal fields: the name,
// the first live workspace and its tier, and when the contact signed up. A
// nil contact fills every field with its fallback.
func (d EmailDeps) BroadcastRecipient(ctx context.Context, c *models.EmailContact) (broadcast.Recipient, error) {
	if c == nil {
		return broadcast.Recipient{}, nil
	}
	r := broadcast.Recipient{Name: c.Name, SignupDate: c.CreatedAt}
	if c.AccountID == "" || d.Contacts == nil {
		return r, nil
	}
	ws, err := d.Contacts.Workspaces(ctx, []string{c.AccountID})
	if err != nil {
		return r, err
	}
	for _, w := range ws[c.AccountID] {
		if w.WorkspaceStatus != string(models.TenantStatusDeleted) {
			r.WorkspaceName, r.Plan = w.TenantName, w.TierName
			break
		}
	}
	return r, nil
}

// RenderBroadcast renders b for address, filled for rcpt. doc replaces the
// broadcast's stored content when set, for a preview of unsaved edits. The
// footer's links are signed for address and its topic unsubscribe names
// logID. An invalid document is a broadcast.Error; errNoLinkSecret means no
// link can be signed.
func (d EmailDeps) RenderBroadcast(ctx context.Context, b *models.EmailBroadcast, doc broadcast.Document, address string, rcpt broadcast.Recipient, logID string) (BroadcastEmail, error) {
	if doc == nil {
		var err error
		if doc, err = broadcast.Parse(b.Content); err != nil {
			return BroadcastEmail{}, err
		}
	}
	footer := broadcast.Footer{TopicName: b.Topic, PostalAddress: d.PostalAddress}
	if b.Topic != "" && d.Topics != nil {
		topic, err := d.Topics.Get(ctx, b.Topic)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return BroadcastEmail{}, err
		}
		if err == nil {
			footer.TopicName = topic.Name
		}
	}
	secret := ""
	if d.LinkSecret != nil {
		var err error
		if secret, err = d.LinkSecret(ctx); err != nil {
			return BroadcastEmail{}, err
		}
	}
	if secret == "" {
		return BroadcastEmail{}, errNoLinkSecret
	}
	footer.PreferencesURL = d.preferencesURL(secret, address)
	footer.UnsubscribeURL = d.topicUnsubscribeURL(secret, address, b.Topic, logID)
	out, err := broadcast.Render(doc, broadcast.Options{
		PreviewText: b.PreviewText,
		Campaign:    broadcast.Slug(b.Name),
		Recipient:   rcpt,
		Footer:      footer,
	})
	return BroadcastEmail{Rendered: out, UnsubscribeURL: footer.UnsubscribeURL}, err
}
