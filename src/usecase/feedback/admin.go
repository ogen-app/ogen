package feedback

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"expvar"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// Admin limits.
const (
	MaxReplyRunes = 10000
	maxTags       = 10
	// EditWindow is how long a message stays editable by its author.
	EditWindow = 5 * time.Minute
	// notificationBodyRunes bounds a reply quoted in a notification.
	notificationBodyRunes = 280
)

// Notification types a tester gets.
const (
	NotificationReply  = "feedback.reply"
	NotificationStatus = "feedback.status"
)

// Activity types the admin side records on the workspace's feed.
const (
	activityStatusChanged = "feedback_status_changed"
	activityReplied       = "feedback_replied"
)

var (
	adminWrites   = expvar.NewMap("ogen_feedback_admin_writes_total")
	notifications = expvar.NewMap("ogen_feedback_notifications_total")
)

var tagPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

// rejectReasons word why an item is not planned, for the tester.
var rejectReasons = map[string]string{
	"wont_do":           "Won't do",
	"works_as_intended": "Works as intended",
	"cannot_reproduce":  "Can't reproduce",
	"out_of_scope":      "Out of scope",
}

// ReasonLabel words a rejection reason for the tester; an unknown code is
// returned as is.
func ReasonLabel(code string) string {
	return cmp.Or(rejectReasons[code], code)
}

// issueStateTypes are the Linear state types a link can carry.
var issueStateTypes = []string{"", "triage", "backlog", "unstarted", "started", "completed", "canceled"}

// Notifier writes in-app notifications inside a transaction and wakes live
// streams once it committed; *notify.Service implements it.
type Notifier interface {
	EmitTx(ctx context.Context, tx bun.IDB, userID string, spec notify.Spec) (*models.Notification, error)
	Publish(ctx context.Context, n *models.Notification)
}

// Emailer queues feedback emails inside a transaction; *queues.Enqueuer
// implements it.
type Emailer interface {
	EnqueueFeedbackEmailTx(ctx context.Context, tx *sql.Tx, userID, tenantID, templateKey, key string, view models.FeedbackEmailView) error
}

// ActivityWriter records events on a workspace's activity feed.
type ActivityWriter interface {
	Insert(ctx context.Context, events []*models.ActivityEvent) error
}

// SettingsReader reads the feedback settings.
type SettingsReader interface {
	Settings(ctx context.Context) (models.FeedbackSettings, error)
}

// Admin is the feedback inbox as Harbor runs it: the writes, and telling the
// testers about the ones that matter to them.
type Admin struct {
	repo     repository.FeedbackAdminRepository
	settings SettingsReader
	notifier Notifier
	emails   Emailer
	activity ActivityWriter
	appURL   string
}

// NewAdmin returns the admin use case. A nil notifier, emailer or activity
// writer skips that channel.
func NewAdmin(repo repository.FeedbackAdminRepository, settings SettingsReader, notifier Notifier, emails Emailer, activity ActivityWriter, appURL string) *Admin {
	return &Admin{repo: repo, settings: settings, notifier: notifier, emails: emails, activity: activity, appURL: strings.TrimRight(appURL, "/")}
}

// Actor is who made a write.
type Actor = repository.FeedbackActor

// BulkResult is what a bulk write changed and what it left alone.
type BulkResult struct {
	Updated []repository.FeedbackAdminRow
	Skipped []repository.FeedbackChange
}

// StatusInput moves items to To. Message, when set, is a reply stored with
// the change and carried by what the tester is told. Silent tells nobody.
type StatusInput struct {
	IDs     []string
	To      models.FeedbackStatus
	Reason  string
	Message string
	Silent  bool
	Actor   Actor
}

func checkActor(a Actor) error {
	switch a.Kind {
	case repository.FeedbackActorAdmin:
		if strings.TrimSpace(a.Email) == "" {
			return invalid("actor.email", "is required for an admin")
		}
	case repository.FeedbackActorLinear, repository.FeedbackActorSystem:
	default:
		return invalid("actor.kind", "must be admin, linear or system")
	}
	return nil
}

func checkIDs(ids []string) ([]string, error) {
	out := slices.Compact(slices.Sorted(slices.Values(ids)))
	if len(out) == 0 || out[0] == "" {
		return nil, invalid("ids", "are required")
	}
	return out, nil
}

// checkMove validates a status an admin moves items to.
func checkMove(to models.FeedbackStatus, reason string) error {
	switch {
	case !to.Valid():
		return invalid("status", "is unknown")
	case to == models.FeedbackStatusDuplicate:
		return invalid("status", "duplicate is set by MarkDuplicate")
	case to == models.FeedbackStatusRejected:
		if _, ok := rejectReasons[reason]; !ok {
			return invalid("reason", "must be wont_do, works_as_intended, cannot_reproduce or out_of_scope")
		}
	case reason != "":
		return invalid("reason", "goes with rejected only")
	}
	return nil
}

func checkBody(field, body string, required bool) (string, error) {
	body = strings.TrimSpace(body)
	if body == "" && required {
		return "", invalid(field, "is required")
	}
	if utf8.RuneCountInString(body) > MaxReplyRunes {
		return "", invalid(field, "must be at most 10,000 characters")
	}
	return body, nil
}

// notifiesStatus reports whether the tester is told about a move to s.
func notifiesStatus(s models.FeedbackStatus) bool {
	switch s {
	case models.FeedbackStatusBacklog, models.FeedbackStatusInDevelopment, models.FeedbackStatusDone, models.FeedbackStatusRejected:
		return true
	default:
		return false
	}
}

// SetStatus moves items. A Linear actor's move skips items an admin moved
// by hand since.
func (a *Admin) SetStatus(ctx context.Context, in StatusInput) (BulkResult, error) {
	ids, err := checkIDs(in.IDs)
	if err != nil {
		return BulkResult{}, err
	}
	if err := checkActor(in.Actor); err != nil {
		return BulkResult{}, err
	}
	if err := checkMove(in.To, in.Reason); err != nil {
		return BulkResult{}, err
	}
	msg, err := checkBody("message", in.Message, false)
	if err != nil {
		return BulkResult{}, err
	}
	ch := repository.FeedbackStatusChange{
		To: in.To, Reason: in.Reason, Actor: in.Actor,
		Notifying: !in.Silent && (notifiesStatus(in.To) || msg != ""),
	}
	if msg != "" {
		if ch.Reply, err = a.reply(ctx, msg, in.Actor); err != nil {
			return BulkResult{}, err
		}
	}
	var sent []*models.Notification
	changes, err := a.repo.SetStatus(ctx, ids, ch, func(ctx context.Context, tx repository.FeedbackTx, changes []repository.FeedbackChange) error {
		if in.Silent {
			return nil
		}
		d := a.newDelivery(tx)
		if err := d.status(ctx, changes, in.To, in.Reason); err != nil {
			return err
		}
		sent = d.sent
		return nil
	})
	if err != nil {
		return BulkResult{}, err
	}
	adminWrites.Add("set_status", 1)
	a.publish(ctx, sent)
	res, err := a.result(ctx, changes)
	if err != nil {
		return BulkResult{}, err
	}
	a.record(ctx, changes, res.Updated, activityStatusChanged, string(in.To))
	a.record(ctx, replied(changes), res.Updated, activityReplied, "")
	return res, nil
}

// MarkDuplicate merges items into the root of originalID. Their testers are
// told once each.
func (a *Admin) MarkDuplicate(ctx context.Context, ids []string, originalID string, silent bool, actor Actor) (BulkResult, *repository.FeedbackAdminRow, error) {
	ids, err := checkIDs(ids)
	if err != nil {
		return BulkResult{}, nil, err
	}
	if err := checkActor(actor); err != nil {
		return BulkResult{}, nil, err
	}
	if originalID == "" {
		return BulkResult{}, nil, invalid("original_id", "is required")
	}
	var sent []*models.Notification
	rootID, changes, err := a.repo.MarkDuplicate(ctx, ids, originalID, actor, !silent, func(ctx context.Context, tx repository.FeedbackTx, changes []repository.FeedbackChange) error {
		if silent {
			return nil
		}
		d := a.newDelivery(tx)
		if err := d.merged(ctx, changes); err != nil {
			return err
		}
		sent = d.sent
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return BulkResult{}, nil, ErrNotFound
	}
	if err != nil {
		return BulkResult{}, nil, err
	}
	adminWrites.Add("mark_duplicate", 1)
	a.publish(ctx, sent)
	res, err := a.result(ctx, changes)
	if err != nil {
		return BulkResult{}, nil, err
	}
	roots, err := a.repo.ByIDs(ctx, []string{rootID})
	if err != nil {
		return BulkResult{}, nil, err
	}
	a.record(ctx, changes, res.Updated, activityStatusChanged, string(models.FeedbackStatusDuplicate))
	var root *repository.FeedbackAdminRow
	if len(roots) == 1 {
		root = &roots[0]
	}
	return res, root, nil
}

// Assign sets or, with email "", clears the assignee of items.
func (a *Admin) Assign(ctx context.Context, ids []string, email string, actor Actor) (BulkResult, error) {
	ids, err := checkIDs(ids)
	if err != nil {
		return BulkResult{}, err
	}
	if err := checkActor(actor); err != nil {
		return BulkResult{}, err
	}
	email = strings.TrimSpace(email)
	if email != "" && !strings.Contains(email, "@") {
		return BulkResult{}, invalid("assignee_email", "must be an email")
	}
	changes, err := a.repo.Assign(ctx, ids, email, actor)
	if err != nil {
		return BulkResult{}, err
	}
	adminWrites.Add("assign", 1)
	return a.result(ctx, changes)
}

// SetTags replaces an item's tags.
func (a *Admin) SetTags(ctx context.Context, id string, tags []string, actor Actor) (*repository.FeedbackAdminRow, error) {
	if err := checkActor(actor); err != nil {
		return nil, err
	}
	tags = slices.Compact(slices.Sorted(slices.Values(tags)))
	if len(tags) > maxTags {
		return nil, invalid("tags", "at most 10")
	}
	for _, t := range tags {
		if !tagPattern.MatchString(t) {
			return nil, invalid("tags", "must be lower-case letters, digits and dashes, at most 32")
		}
	}
	err := a.repo.SetTags(ctx, id, tags, actor)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	adminWrites.Add("set_tags", 1)
	return a.one(ctx, id)
}

// MessageInput is a reply to the tester or an internal note, optionally
// moving the item to NextStatus in the same write.
type MessageInput struct {
	FeedbackID string
	Body       string
	Internal   bool
	NextStatus models.FeedbackStatus
	Reason     string
	Silent     bool
	Actor      Actor
}

// AddMessage stores a reply or note. A reply is the tester's to read: they
// are told, together with the status when NextStatus is one they're told
// about.
func (a *Admin) AddMessage(ctx context.Context, in MessageInput) (*models.FeedbackMessage, *repository.FeedbackAdminRow, error) {
	nm, next, err := a.messageWrite(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	var sent []*models.Notification
	msg, change, err := a.repo.AddMessage(ctx, nm, next, func(ctx context.Context, tx repository.FeedbackTx, changes []repository.FeedbackChange) error {
		if in.Silent {
			return nil
		}
		d := a.newDelivery(tx)
		c := changes[0]
		if in.Internal {
			// A note isn't the tester's; a status it moves to may be.
			c.Message = nil
		}
		if err := d.status(ctx, []repository.FeedbackChange{c}, in.NextStatus, in.Reason); err != nil {
			return err
		}
		sent = d.sent
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	adminWrites.Add("add_message", 1)
	a.publish(ctx, sent)
	row, err := a.one(ctx, in.FeedbackID)
	if err != nil {
		return nil, nil, err
	}
	rows := []repository.FeedbackAdminRow{*row}
	if change != nil {
		a.record(ctx, []repository.FeedbackChange{*change}, rows, activityStatusChanged, string(in.NextStatus))
	}
	if !in.Internal {
		a.record(ctx, []repository.FeedbackChange{{ID: row.ID}}, rows, activityReplied, "")
	}
	return msg, row, nil
}

// messageWrite validates in and shapes the message and, with NextStatus, the
// status change it stores.
func (a *Admin) messageWrite(ctx context.Context, in MessageInput) (repository.FeedbackNewMessage, *repository.FeedbackStatusChange, error) {
	if err := checkActor(in.Actor); err != nil {
		return repository.FeedbackNewMessage{}, nil, err
	}
	body, err := checkBody("body", in.Body, true)
	if err != nil {
		return repository.FeedbackNewMessage{}, nil, err
	}
	nm := repository.FeedbackNewMessage{
		FeedbackID: in.FeedbackID, Body: body, Internal: in.Internal, Actor: in.Actor,
		Notifying: !in.Silent && !in.Internal,
	}
	if !in.Internal {
		r, err := a.reply(ctx, body, in.Actor)
		if err != nil {
			return repository.FeedbackNewMessage{}, nil, err
		}
		nm.AuthorLabel = r.AuthorLabel
	}
	if in.NextStatus == "" {
		return nm, nil, nil
	}
	if err := checkMove(in.NextStatus, in.Reason); err != nil {
		return repository.FeedbackNewMessage{}, nil, err
	}
	return nm, &repository.FeedbackStatusChange{
		To: in.NextStatus, Reason: in.Reason, Actor: in.Actor,
		Notifying: !in.Silent && notifiesStatus(in.NextStatus),
	}, nil
}

// EditMessage edits a message within EditWindow, by its author. The tester
// isn't told again.
func (a *Admin) EditMessage(ctx context.Context, id, body string, actor Actor) (*models.FeedbackMessage, error) {
	if err := checkActor(actor); err != nil {
		return nil, err
	}
	body, err := checkBody("body", body, true)
	if err != nil {
		return nil, err
	}
	m, err := a.repo.EditMessage(ctx, id, body, actor, EditWindow)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err == nil {
		adminWrites.Add("edit_message", 1)
	}
	return m, err
}

// SetIssueLinks records the Linear issues items are linked to.
func (a *Admin) SetIssueLinks(ctx context.Context, ids []string, links []models.FeedbackIssueLink, mode repository.FeedbackLinkMode, actor Actor) (BulkResult, error) {
	ids, err := checkIDs(ids)
	if err != nil {
		return BulkResult{}, err
	}
	if err := checkActor(actor); err != nil {
		return BulkResult{}, err
	}
	if !mode.Valid() {
		return BulkResult{}, invalid("mode", "must be replace, add or remove")
	}
	for _, l := range links {
		if l.IssueID == "" || (mode != repository.FeedbackLinksRemove && l.Key == "") {
			return BulkResult{}, invalid("links", "need an issue_id and a key")
		}
		if !slices.Contains(issueStateTypes, l.StateType) {
			return BulkResult{}, invalid("links.state_type", "is unknown")
		}
	}
	changes, err := a.repo.SetIssueLinks(ctx, ids, links, mode, actor)
	if err != nil {
		return BulkResult{}, err
	}
	adminWrites.Add("set_issue_links", 1)
	return a.result(ctx, changes)
}

// result splits changes into the updated items, read back, and the skipped.
func (a *Admin) result(ctx context.Context, changes []repository.FeedbackChange) (BulkResult, error) {
	var res BulkResult
	var ids []string
	for _, c := range changes {
		if c.Skipped != "" {
			res.Skipped = append(res.Skipped, c)
			continue
		}
		ids = append(ids, c.ID)
	}
	rows, err := a.repo.ByIDs(ctx, ids)
	res.Updated = rows
	return res, err
}

func (a *Admin) one(ctx context.Context, id string) (*repository.FeedbackAdminRow, error) {
	rows, err := a.repo.ByIDs(ctx, []string{id})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

// reply signs a reply by actor with the settings' sign_as.
func (a *Admin) reply(ctx context.Context, body string, actor Actor) (*repository.FeedbackReply, error) {
	st, err := a.settings.Settings(ctx)
	if err != nil {
		return nil, err
	}
	return &repository.FeedbackReply{Body: body, AuthorLabel: SignAs(st.SignAs, actor)}, nil
}

// SignAs labels a reply by actor: sign_as with {first_name} replaced by the
// first word of their name, or of their email.
func SignAs(signAs string, actor Actor) string {
	first, _, _ := strings.Cut(strings.TrimSpace(actor.Name), " ")
	if first == "" {
		local, _, _ := strings.Cut(actor.Email, "@")
		first = local
	}
	if first == "" {
		first = "Ogen"
	}
	return strings.ReplaceAll(cmp.Or(signAs, models.DefaultFeedbackSignAs), "{first_name}", first)
}

// record adds the changed items to their workspaces' activity feeds.
func (a *Admin) record(ctx context.Context, changes []repository.FeedbackChange, rows []repository.FeedbackAdminRow, typ, tag string) {
	if a.activity == nil {
		return
	}
	byID := map[string]repository.FeedbackAdminRow{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	var events []*models.ActivityEvent
	for _, c := range changes {
		r, ok := byID[c.ID]
		if !ok || c.Skipped != "" || c.Unchanged && typ == activityStatusChanged {
			continue
		}
		id, err := models.NewID()
		if err != nil {
			return
		}
		e := &models.ActivityEvent{
			ID: id, Category: "feedback", Type: typ, EntityType: "feedback", EntityID: r.ID,
			Source: "harbor", OccurredAt: time.Now().UTC(),
		}
		if tag != "" {
			e.Tags = models.StringSlice{tag}
		}
		e.TenantID = r.TenantID
		events = append(events, e)
	}
	if len(events) == 0 {
		return
	}
	if err := a.activity.Insert(tenantctx.WithSystem(ctx), events); err != nil {
		slog.WarnContext(ctx, "feedback admin: activity not recorded", logging.AttrComponent, "feedback", logging.AttrError, err)
	}
}

// replied are the changes that stored a reply.
func replied(changes []repository.FeedbackChange) []repository.FeedbackChange {
	var out []repository.FeedbackChange
	for _, c := range changes {
		if c.Message != nil {
			c.Unchanged = false
			out = append(out, c)
		}
	}
	return out
}

// clip shortens a reply quoted in a notification.
func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= notificationBodyRunes {
		return s
	}
	return string([]rune(s)[:notificationBodyRunes-1]) + "…"
}
