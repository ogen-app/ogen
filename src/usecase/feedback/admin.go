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

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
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

// Notifier delivers in-app notifications; *notify.Service implements it.
type Notifier interface {
	Emit(ctx context.Context, userID string, spec notify.Spec) error
}

// Emailer queues feedback emails; *queues.Enqueuer implements it.
type Emailer interface {
	EnqueueFeedbackEmail(ctx context.Context, userID, tenantID, templateKey, key string, view models.FeedbackEmailView) error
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
	changes, err := a.repo.SetStatus(ctx, ids, ch)
	if err != nil {
		return BulkResult{}, err
	}
	adminWrites.Add("set_status", 1)
	res, err := a.result(ctx, changes)
	if err != nil {
		return BulkResult{}, err
	}
	if !in.Silent {
		a.tellStatus(ctx, changes, res.Updated, in.To, in.Reason)
	}
	a.record(ctx, changes, res.Updated, activityStatusChanged, string(in.To))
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
	rootID, changes, err := a.repo.MarkDuplicate(ctx, ids, originalID, actor, !silent)
	if errors.Is(err, sql.ErrNoRows) {
		return BulkResult{}, nil, ErrNotFound
	}
	if err != nil {
		return BulkResult{}, nil, err
	}
	adminWrites.Add("mark_duplicate", 1)
	res, err := a.result(ctx, changes)
	if err != nil {
		return BulkResult{}, nil, err
	}
	roots, err := a.repo.ByIDs(ctx, []string{rootID})
	if err != nil {
		return BulkResult{}, nil, err
	}
	if !silent {
		a.tellMerged(ctx, changes, res.Updated)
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
	msg, change, err := a.repo.AddMessage(ctx, nm, next)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	adminWrites.Add("add_message", 1)
	row, err := a.one(ctx, in.FeedbackID)
	if err != nil {
		return nil, nil, err
	}
	rows := []repository.FeedbackAdminRow{*row}
	moved := change != nil && change.Skipped == "" && !change.Unchanged
	switch {
	case in.Silent:
	case moved && notifiesStatus(in.NextStatus):
		if !in.Internal {
			change.Message = msg
		}
		a.tellStatus(ctx, []repository.FeedbackChange{*change}, rows, in.NextStatus, in.Reason)
	case !in.Internal:
		a.tellReply(ctx, *row, msg)
	}
	if moved {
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

// recipient is a tester to tell about an item: their membership, and the item
// of theirs the notification links to.
type recipient struct {
	userID string
	row    *repository.FeedbackAdminRow
}

// recipients are the testers of rows, plus, when withFollowers, the testers of
// items merged into them. A removed tester has no membership and is skipped.
func (a *Admin) recipients(ctx context.Context, rows []repository.FeedbackAdminRow, withFollowers bool) map[string][]recipient {
	out := map[string][]recipient{}
	for i := range rows {
		if r := &rows[i]; r.MemberID != nil {
			out[r.ID] = append(out[r.ID], recipient{userID: *r.MemberID, row: r})
		}
	}
	if !withFollowers {
		return out
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	followers, err := a.repo.Followers(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "feedback admin: followers not read; their testers aren't told", logging.AttrComponent, "feedback", logging.AttrError, err)
		return out
	}
	for i := range followers {
		f := &followers[i]
		if f.MemberID == nil || f.MergedIntoID == nil {
			continue
		}
		// One notification per tester per item, however many of theirs merged.
		if slices.ContainsFunc(out[*f.MergedIntoID], func(r recipient) bool { return r.userID == *f.MemberID }) {
			continue
		}
		out[*f.MergedIntoID] = append(out[*f.MergedIntoID], recipient{userID: *f.MemberID, row: f})
	}
	return out
}

// tellStatus tells the testers of moved items, and of the items merged into
// them, about a status they care about; done and rejected also get one email
// per tester listing their items.
func (a *Admin) tellStatus(ctx context.Context, changes []repository.FeedbackChange, rows []repository.FeedbackAdminRow, to models.FeedbackStatus, reason string) {
	byID := map[string]repository.FeedbackChange{}
	for _, c := range changes {
		byID[c.ID] = c
	}
	var moved, replied []repository.FeedbackAdminRow
	for _, r := range rows {
		c := byID[r.ID]
		switch {
		case !c.Unchanged && notifiesStatus(to):
			moved = append(moved, r)
		case c.Message != nil:
			replied = append(replied, r)
		}
	}
	for _, r := range replied {
		a.tellReply(ctx, r, byID[r.ID].Message)
	}
	emails := map[recipientKey][]models.FeedbackEmailItem{}
	for rootID, rcpts := range a.recipients(ctx, moved, true) {
		msg := byID[rootID].Message
		for _, rc := range rcpts {
			item := a.emailItem(rc.row, to, reason, msg)
			body := item.Reason
			if msg != nil {
				body = strings.TrimSpace(body + "\n" + clip(msg.Body))
			}
			level := models.NotificationLevelInfo
			if to == models.FeedbackStatusDone {
				level = models.NotificationLevelSuccess
			}
			a.emit(ctx, rc, notify.Spec{
				Level: level, Type: NotificationStatus, Title: item.Label + ": " + item.Title, Body: body,
			}, "status")
			if to == models.FeedbackStatusDone || to == models.FeedbackStatusRejected {
				k := recipientKey{rc.userID, rc.row.TenantID}
				emails[k] = append(emails[k], item)
			}
		}
	}
	for k, items := range emails {
		a.email(ctx, k, templates.KeyFeedbackStatus, "feedback_status:"+string(to), items)
	}
}

// tellMerged tells the testers of merged items, once each.
func (a *Admin) tellMerged(ctx context.Context, changes []repository.FeedbackChange, rows []repository.FeedbackAdminRow) {
	told := map[string]bool{}
	byID := map[string]repository.FeedbackChange{}
	for _, c := range changes {
		byID[c.ID] = c
	}
	for i := range rows {
		r := &rows[i]
		if byID[r.ID].Unchanged || r.MemberID == nil || told[*r.MemberID] {
			continue
		}
		told[*r.MemberID] = true
		a.emit(ctx, recipient{userID: *r.MemberID, row: r}, notify.Spec{
			Level: models.NotificationLevelInfo, Type: NotificationStatus,
			Title: "Merged with a report from another tester", Body: Title(r.Message),
		}, "merged")
	}
}

// tellReply tells an item's tester the Ogen team replied.
func (a *Admin) tellReply(ctx context.Context, r repository.FeedbackAdminRow, msg *models.FeedbackMessage) {
	if r.MemberID == nil || msg == nil {
		return
	}
	a.emit(ctx, recipient{userID: *r.MemberID, row: &r}, notify.Spec{
		Level: models.NotificationLevelInfo, Type: NotificationReply,
		Title: "The Ogen team replied to “" + Title(r.Message) + "”", Body: clip(msg.Body),
	}, "reply")
}

func (a *Admin) emit(ctx context.Context, rc recipient, spec notify.Spec, kind string) {
	if a.notifier == nil {
		return
	}
	spec.EntityType, spec.EntityID, spec.ActionURL = "feedback", rc.row.ID, "/feedback/"+rc.row.ID
	// A notification belongs to the tester's workspace.
	tctx := tenantctx.With(ctx, rc.row.TenantID)
	if err := a.notifier.Emit(tctx, rc.userID, spec); err != nil {
		slog.WarnContext(ctx, "feedback admin: notification not sent", logging.AttrComponent, "feedback",
			"feedback_id", rc.row.ID, logging.AttrError, err)
		return
	}
	notifications.Add(kind, 1)
}

type recipientKey struct{ userID, tenantID string }

func (a *Admin) email(ctx context.Context, k recipientKey, templateKey, keyPrefix string, items []models.FeedbackEmailItem) {
	if a.emails == nil {
		return
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.DisplayID)
	}
	key := keyPrefix + ":" + k.userID + ":" + strings.Join(ids, ",") + ":" + time.Now().UTC().Format(time.RFC3339)
	if err := a.emails.EnqueueFeedbackEmail(ctx, k.userID, k.tenantID, templateKey, key, models.FeedbackEmailView{Items: items}); err != nil {
		slog.WarnContext(ctx, "feedback admin: email not queued", logging.AttrComponent, "feedback",
			"user_id", k.userID, logging.AttrError, err)
		return
	}
	notifications.Add("email."+templateKey, 1)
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

// clip shortens a reply quoted in a notification.
func clip(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= notificationBodyRunes {
		return s
	}
	return string([]rune(s)[:notificationBodyRunes-1]) + "…"
}
