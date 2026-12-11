package feedback

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// recipient is a tester to tell about an item: their membership, and the item
// of theirs the notification links to.
type recipient struct {
	userID string
	row    *repository.FeedbackAdminRow
}

type recipientKey struct{ userID, tenantID string }

// delivery writes what testers are told about one change, inside the
// change's transaction: notifications rows and queued emails commit or roll
// back with it. The notifications are published to live streams once the
// transaction has committed.
type delivery struct {
	a      *Admin
	tx     repository.FeedbackTx
	sent   []*models.Notification
	emails map[recipientKey][]models.FeedbackEmailItem
	order  []recipientKey
}

func (a *Admin) newDelivery(tx repository.FeedbackTx) *delivery {
	return &delivery{a: a, tx: tx, emails: map[recipientKey][]models.FeedbackEmailItem{}}
}

// publish wakes the recipients' live streams after the write committed.
func (a *Admin) publish(ctx context.Context, sent []*models.Notification) {
	if a.notifier == nil {
		return
	}
	for _, n := range sent {
		a.notifier.Publish(tenantctx.With(ctx, n.TenantID), n)
	}
}

// recipients are the testers of rows, plus, when withFollowers, the testers of
// items merged into them, once per tester per item. A removed tester has no
// membership and is skipped.
func (d *delivery) recipients(ctx context.Context, rows []repository.FeedbackAdminRow, withFollowers bool) (map[string][]recipient, error) {
	out := map[string][]recipient{}
	for i := range rows {
		if r := &rows[i]; r.MemberID != nil {
			out[r.ID] = append(out[r.ID], recipient{userID: *r.MemberID, row: r})
		}
	}
	if !withFollowers {
		return out, nil
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	followers, err := d.tx.Followers(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range followers {
		f := &followers[i]
		if f.MemberID == nil || f.MergedIntoID == nil {
			continue
		}
		if slices.ContainsFunc(out[*f.MergedIntoID], func(r recipient) bool { return r.userID == *f.MemberID }) {
			continue
		}
		out[*f.MergedIntoID] = append(out[*f.MergedIntoID], recipient{userID: *f.MemberID, row: f})
	}
	return out, nil
}

// status tells the testers of moved items, and of the items merged into them,
// about a status they care about, and queues one email per tester for done and
// rejected. A change that only carried a reply, or whose move was skipped
// after its reply was saved, is told as a reply.
func (d *delivery) status(ctx context.Context, changes []repository.FeedbackChange, to models.FeedbackStatus, reason string) error {
	byID := map[string]repository.FeedbackChange{}
	var ids []string
	for _, c := range changes {
		if c.Skipped == "" || c.Message != nil {
			byID[c.ID] = c
			ids = append(ids, c.ID)
		}
	}
	rows, err := d.tx.ByIDs(ctx, ids)
	if err != nil {
		return err
	}
	var moved []repository.FeedbackAdminRow
	for _, r := range rows {
		c := byID[r.ID]
		switch {
		case c.Skipped == "" && !c.Unchanged && notifiesStatus(to):
			moved = append(moved, r)
		case c.Message != nil:
			if err := d.reply(ctx, r, c.Message); err != nil {
				return err
			}
		}
	}
	rcpts, err := d.recipients(ctx, moved, true)
	if err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(rcpts)) {
		msg := byID[id].Message
		for _, rc := range rcpts[id] {
			item := d.a.emailItem(rc.row, to, reason, msg)
			body := item.Reason
			if msg != nil {
				body = strings.TrimSpace(body + "\n" + clip(msg.Body))
			}
			level := models.NotificationLevelInfo
			if to == models.FeedbackStatusDone {
				level = models.NotificationLevelSuccess
			}
			if err := d.emit(ctx, rc, notify.Spec{Level: level, Type: NotificationStatus, Title: item.Label + ": " + item.Title, Body: body}, "status"); err != nil {
				return err
			}
			if to == models.FeedbackStatusDone || to == models.FeedbackStatusRejected {
				d.queue(recipientKey{rc.userID, rc.row.TenantID}, item)
			}
		}
	}
	return d.sendEmails(ctx, templates.KeyFeedbackStatus, "feedback_status:"+string(to))
}

// merged tells the testers of merged items, once each.
func (d *delivery) merged(ctx context.Context, changes []repository.FeedbackChange) error {
	var ids []string
	for _, c := range changes {
		if c.Skipped == "" && !c.Unchanged {
			ids = append(ids, c.ID)
		}
	}
	rows, err := d.tx.ByIDs(ctx, ids)
	if err != nil {
		return err
	}
	told := map[string]bool{}
	for i := range rows {
		r := &rows[i]
		if r.MemberID == nil || told[*r.MemberID] {
			continue
		}
		told[*r.MemberID] = true
		if err := d.emit(ctx, recipient{userID: *r.MemberID, row: r}, notify.Spec{
			Level: models.NotificationLevelInfo, Type: NotificationStatus,
			Title: "Merged with a report from another tester", Body: Title(r.Message),
		}, "merged"); err != nil {
			return err
		}
	}
	return nil
}

// reply tells an item's tester the Ogen team replied.
func (d *delivery) reply(ctx context.Context, r repository.FeedbackAdminRow, msg *models.FeedbackMessage) error {
	if r.MemberID == nil || msg == nil {
		return nil
	}
	return d.emit(ctx, recipient{userID: *r.MemberID, row: &r}, notify.Spec{
		Level: models.NotificationLevelInfo, Type: NotificationReply,
		Title: "The Ogen team replied to “" + Title(r.Message) + "”", Body: clip(msg.Body),
	}, "reply")
}

func (d *delivery) emit(ctx context.Context, rc recipient, spec notify.Spec, kind string) error {
	if d.a.notifier == nil {
		return nil
	}
	spec.EntityType, spec.EntityID, spec.ActionURL = "feedback", rc.row.ID, "/feedback/"+rc.row.ID
	// A notification belongs to the tester's workspace.
	n, err := d.a.notifier.EmitTx(tenantctx.With(ctx, rc.row.TenantID), d.tx.DB(), rc.userID, spec)
	if err != nil {
		return err
	}
	if n != nil {
		d.sent = append(d.sent, n)
		notifications.Add(kind, 1)
	}
	return nil
}

func (d *delivery) queue(k recipientKey, item models.FeedbackEmailItem) {
	if _, ok := d.emails[k]; !ok {
		d.order = append(d.order, k)
	}
	d.emails[k] = append(d.emails[k], item)
}

// sendEmails queues one email per tester, in the transaction.
func (d *delivery) sendEmails(ctx context.Context, templateKey, keyPrefix string) error {
	if d.a.emails == nil {
		return nil
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	for _, k := range d.order {
		items := d.emails[k]
		ids := make([]string, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.DisplayID)
		}
		key := keyPrefix + ":" + k.userID + ":" + strings.Join(ids, ",") + ":" + stamp
		if err := d.a.emails.EnqueueFeedbackEmailTx(ctx, d.tx.SQL(), k.userID, k.tenantID, templateKey, key, models.FeedbackEmailView{Items: items}); err != nil {
			return err
		}
		notifications.Add("email."+templateKey, 1)
	}
	return nil
}

// emailItem words an item of r's tester moved to to, carrying msg.
func (a *Admin) emailItem(r *repository.FeedbackAdminRow, to models.FeedbackStatus, reason string, msg *models.FeedbackMessage) models.FeedbackEmailItem {
	item := models.FeedbackEmailItem{
		DisplayID: r.DisplayID(), Title: Title(r.Message), Label: StatusLabel(to, r.Type),
		URL: a.appURL + "/feedback/" + r.ID,
	}
	if reason != "" {
		item.Reason = ReasonLabel(reason)
	}
	if msg != nil {
		item.Message, item.MessageAuthor = msg.Body, msg.AuthorLabel
	}
	return item
}
