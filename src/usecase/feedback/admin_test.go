package feedback

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// fakeAdminRepo records the change it was asked for and answers with rows.
type fakeAdminRepo struct {
	repository.FeedbackAdminRepository
	rows      map[string]repository.FeedbackAdminRow
	followers []repository.FeedbackAdminRow
	changes   []repository.FeedbackChange
	got       repository.FeedbackStatusChange
	msg       *models.FeedbackMessage
}

func (r *fakeAdminRepo) SetStatus(ctx context.Context, _ []string, ch repository.FeedbackStatusChange, deliver repository.FeedbackDeliver) ([]repository.FeedbackChange, error) {
	r.got = ch
	out := slices.Clone(r.changes)
	if ch.Reply != nil {
		for i := range out {
			if out[i].Skipped == "" {
				out[i].Message = &models.FeedbackMessage{Body: ch.Reply.Body, AuthorLabel: ch.Reply.AuthorLabel}
			}
		}
	}
	return out, r.deliver(ctx, deliver, out)
}

func (r *fakeAdminRepo) MarkDuplicate(ctx context.Context, _ []string, _ string, _ repository.FeedbackActor, notifying bool, deliver repository.FeedbackDeliver) (string, []repository.FeedbackChange, error) {
	r.got.Notifying = notifying
	return "root", r.changes, r.deliver(ctx, deliver, r.changes)
}

func (r *fakeAdminRepo) AddMessage(ctx context.Context, nm repository.FeedbackNewMessage, next *repository.FeedbackStatusChange, deliver repository.FeedbackDeliver) (*models.FeedbackMessage, *repository.FeedbackChange, error) {
	r.msg = &models.FeedbackMessage{Body: nm.Body, Internal: nm.Internal, AuthorLabel: nm.AuthorLabel}
	changes := []repository.FeedbackChange{{ID: nm.FeedbackID, Unchanged: true}}
	var change *repository.FeedbackChange
	if next != nil {
		r.got = *next
		changes[0].Unchanged = false
		change = &changes[0]
	}
	changes[0].Message = r.msg
	return r.msg, change, r.deliver(ctx, deliver, changes)
}

// deliver runs a write's delivery step, as the repository does before commit.
func (r *fakeAdminRepo) deliver(ctx context.Context, deliver repository.FeedbackDeliver, changes []repository.FeedbackChange) error {
	if deliver == nil {
		return nil
	}
	return deliver(ctx, fakeTx{r}, changes)
}

type fakeTx struct{ r *fakeAdminRepo }

func (t fakeTx) ByIDs(ctx context.Context, ids []string) ([]repository.FeedbackAdminRow, error) {
	return t.r.ByIDs(ctx, ids)
}

func (t fakeTx) Followers(ctx context.Context, ids []string) ([]repository.FeedbackAdminRow, error) {
	return t.r.Followers(ctx, ids)
}

func (fakeTx) DB() bun.IDB  { return nil }
func (fakeTx) SQL() *sql.Tx { return nil }

func (r *fakeAdminRepo) ByIDs(_ context.Context, ids []string) ([]repository.FeedbackAdminRow, error) {
	var out []repository.FeedbackAdminRow
	for _, id := range ids {
		if row, ok := r.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *fakeAdminRepo) Followers(context.Context, []string) ([]repository.FeedbackAdminRow, error) {
	return r.followers, nil
}

type sentNotification struct {
	user, tenant string
	spec         notify.Spec
}

type fakeNotifier struct {
	sent      []sentNotification
	published int
	err       error
}

func (n *fakeNotifier) EmitTx(ctx context.Context, _ bun.IDB, userID string, spec notify.Spec) (*models.Notification, error) {
	if n.err != nil {
		return nil, n.err
	}
	tid, _ := tenantctx.From(ctx)
	n.sent = append(n.sent, sentNotification{userID, tid, spec})
	note := &models.Notification{UserID: userID}
	note.TenantID = tid
	return note, nil
}

func (n *fakeNotifier) Publish(context.Context, *models.Notification) { n.published++ }

type sentEmail struct {
	user, template string
	items          []models.FeedbackEmailItem
}

type fakeEmailer struct{ sent []sentEmail }

func (e *fakeEmailer) EnqueueFeedbackEmailTx(_ context.Context, _ *sql.Tx, userID, _, templateKey, _ string, view models.FeedbackEmailView) error {
	e.sent = append(e.sent, sentEmail{userID, templateKey, view.Items})
	return nil
}

type fakeSettings struct{}

func (fakeSettings) Settings(context.Context) (models.FeedbackSettings, error) {
	return models.DefaultFeedbackSettings(), nil
}

func adminRow(id, tenant, member string, typ models.FeedbackType, msg string) repository.FeedbackAdminRow {
	r := repository.FeedbackAdminRow{Feedback: models.Feedback{ID: id, Number: 7, Type: typ, Message: msg}}
	r.TenantID = tenant
	if member != "" {
		r.MemberID = new(member)
	}
	return r
}

var admin = Actor{Kind: repository.FeedbackActorAdmin, Email: "serhii@ogen.app", Name: "Serhii Herasymov"}

func newAdmin(repo *fakeAdminRepo) (*Admin, *fakeNotifier, *fakeEmailer) {
	n, e := &fakeNotifier{}, &fakeEmailer{}
	return NewAdmin(repo, fakeSettings{}, n, e, nil, "https://app.example/"), n, e
}

func TestSetStatusValidation(t *testing.T) {
	a, _, _ := newAdmin(&fakeAdminRepo{})
	cases := []struct {
		name  string
		in    StatusInput
		field string
	}{
		{"no ids", StatusInput{To: models.FeedbackStatusDone, Actor: admin}, "ids"},
		{"unknown status", StatusInput{IDs: []string{"a"}, To: "closed", Actor: admin}, "status"},
		{"duplicate", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDuplicate, Actor: admin}, "status"},
		{"rejected without reason", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusRejected, Actor: admin}, "reason"},
		{"reason on done", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Reason: "wont_do", Actor: admin}, "reason"},
		{"admin without email", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Actor: Actor{Kind: "admin"}}, "actor.email"},
		{"unknown actor", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Actor: Actor{Kind: "bot"}}, "actor.kind"},
		{"long message", StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Message: strings.Repeat("x", MaxReplyRunes+1), Actor: admin}, "message"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.SetStatus(t.Context(), tc.in)
			if ve, ok := errors.AsType[*ValidationError](err); !ok || ve.Field != tc.field {
				t.Fatalf("err = %v, want a validation error on %s", err, tc.field)
			}
		})
	}
}

func TestSetStatusDoneTellsTestersAndFollowersOnceWithOneEmailEach(t *testing.T) {
	repo := &fakeAdminRepo{
		rows: map[string]repository.FeedbackAdminRow{
			"a": adminRow("a", "t1", "ann", models.FeedbackTypeBug, "Calendar crash"),
			"b": adminRow("b", "t1", "ann", models.FeedbackTypeIdea, "Dark mode"),
			"c": adminRow("c", "t2", "", models.FeedbackTypeBug, "Removed tester's item"),
		},
		changes: []repository.FeedbackChange{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "x", Skipped: repository.FeedbackSkipNotFound}},
	}
	// Two of cat's items were merged into a; she hears once, in her workspace.
	f1 := adminRow("f1", "t3", "cat", models.FeedbackTypeBug, "Crash on drag")
	f1.MergedIntoID = new("a")
	f2 := adminRow("f2", "t3", "cat", models.FeedbackTypeBug, "Crash again")
	f2.MergedIntoID = new("a")
	repo.followers = []repository.FeedbackAdminRow{f1, f2}
	a, n, e := newAdmin(repo)

	res, err := a.SetStatus(t.Context(), StatusInput{
		IDs: []string{"a", "b", "c", "x"}, To: models.FeedbackStatusDone, Message: "Shipped in 1.4", Actor: admin,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 3 || len(res.Skipped) != 1 || res.Skipped[0].ID != "x" {
		t.Fatalf("updated %d skipped %v", len(res.Updated), res.Skipped)
	}
	if !repo.got.Notifying || repo.got.Reply == nil || repo.got.Reply.AuthorLabel != "Serhii · Ogen team" {
		t.Errorf("change = %+v", repo.got)
	}
	var titles []string
	for _, s := range n.sent {
		titles = append(titles, s.user+"@"+s.tenant+" "+s.spec.Title)
	}
	slices.Sort(titles)
	want := []string{"ann@t1 Fixed: Calendar crash", "ann@t1 Shipped: Dark mode", "cat@t3 Fixed: Crash on drag"}
	if !slices.Equal(titles, want) {
		t.Errorf("notifications = %v, want %v", titles, want)
	}
	for _, s := range n.sent {
		if s.spec.Type != NotificationStatus || s.spec.Level != models.NotificationLevelSuccess || !strings.Contains(s.spec.Body, "Shipped in 1.4") {
			t.Errorf("spec = %+v", s.spec)
		}
	}
	if len(e.sent) != 2 {
		t.Fatalf("emails = %+v, want one each for ann and cat", e.sent)
	}
	for _, m := range e.sent {
		switch m.user {
		case "ann":
			if len(m.items) != 2 || m.items[0].MessageAuthor != "Serhii · Ogen team" || !strings.HasPrefix(m.items[0].URL, "https://app.example/feedback/") {
				t.Errorf("ann's email = %+v", m.items)
			}
		case "cat":
			if len(m.items) != 1 || m.items[0].Title != "Crash on drag" {
				t.Errorf("cat's email = %+v", m.items)
			}
		}
	}
}

func TestSetStatusQuietCases(t *testing.T) {
	rows := map[string]repository.FeedbackAdminRow{"a": adminRow("a", "t1", "ann", models.FeedbackTypeBug, "Crash")}

	repo := &fakeAdminRepo{rows: rows, changes: []repository.FeedbackChange{{ID: "a"}}}
	a, n, e := newAdmin(repo)
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Silent: true, Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if repo.got.Notifying || len(n.sent)+len(e.sent) != 0 {
		t.Errorf("silent: notifying %v, sent %d/%d", repo.got.Notifying, len(n.sent), len(e.sent))
	}

	// in_review tells nobody and doesn't mark the item unread.
	repo = &fakeAdminRepo{rows: rows, changes: []repository.FeedbackChange{{ID: "a"}}}
	a, n, _ = newAdmin(repo)
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusInReview, Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if repo.got.Notifying || len(n.sent) != 0 {
		t.Errorf("in_review: notifying %v, sent %v", repo.got.Notifying, n.sent)
	}

	// ...unless it carries a reply, which the tester is told about as one.
	repo = &fakeAdminRepo{rows: rows, changes: []repository.FeedbackChange{{ID: "a"}}}
	a, n, e = newAdmin(repo)
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusInReview, Message: "Looking", Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if !repo.got.Notifying || len(n.sent) != 1 || n.sent[0].spec.Type != NotificationReply || len(e.sent) != 0 {
		t.Errorf("in_review with reply: notifying %v, sent %v, emails %v", repo.got.Notifying, n.sent, e.sent)
	}

	// An item already in the status isn't told again.
	repo = &fakeAdminRepo{rows: rows, changes: []repository.FeedbackChange{{ID: "a", Unchanged: true}}}
	a, n, e = newAdmin(repo)
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if len(n.sent)+len(e.sent) != 0 {
		t.Errorf("unchanged: sent %v, %v", n.sent, e.sent)
	}
}

func TestDeliveryFailureFailsTheWrite(t *testing.T) {
	repo := &fakeAdminRepo{
		rows:    map[string]repository.FeedbackAdminRow{"a": adminRow("a", "t1", "ann", models.FeedbackTypeBug, "Crash")},
		changes: []repository.FeedbackChange{{ID: "a"}},
	}
	a, n, _ := newAdmin(repo)
	n.err = errors.New("notifications down")
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusDone, Actor: admin}); err == nil {
		t.Fatal("a write whose delivery failed reported success")
	}
	if n.published != 0 {
		t.Errorf("published %d before the write committed", n.published)
	}
}

type fakeActivity struct{ types []string }

func (f *fakeActivity) Insert(_ context.Context, events []*models.ActivityEvent) error {
	for _, e := range events {
		f.types = append(f.types, e.Type+":"+e.EntityID)
	}
	return nil
}

func TestStatusReplyRecordsAReply(t *testing.T) {
	repo := &fakeAdminRepo{
		rows: map[string]repository.FeedbackAdminRow{
			"a": adminRow("a", "t1", "ann", models.FeedbackTypeBug, "Crash"),
			"b": adminRow("b", "t1", "ann", models.FeedbackTypeBug, "Freeze"),
		},
		// a was already done: only the reply is new.
		changes: []repository.FeedbackChange{{ID: "a", Unchanged: true}, {ID: "b"}},
	}
	act := &fakeActivity{}
	a := NewAdmin(repo, fakeSettings{}, &fakeNotifier{}, &fakeEmailer{}, act, "")
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a", "b"}, To: models.FeedbackStatusDone, Message: "Shipped", Actor: admin}); err != nil {
		t.Fatal(err)
	}
	want := []string{"feedback_replied:a", "feedback_replied:b", "feedback_status_changed:b"}
	if got := slices.Sorted(slices.Values(act.types)); !slices.Equal(got, want) {
		t.Errorf("activity = %v, want %v", got, want)
	}
}

func TestRejectedCarriesTheWordedReason(t *testing.T) {
	repo := &fakeAdminRepo{
		rows:    map[string]repository.FeedbackAdminRow{"a": adminRow("a", "t1", "ann", models.FeedbackTypeIdea, "Export to PDF")},
		changes: []repository.FeedbackChange{{ID: "a"}},
	}
	a, n, e := newAdmin(repo)
	if _, err := a.SetStatus(t.Context(), StatusInput{IDs: []string{"a"}, To: models.FeedbackStatusRejected, Reason: "out_of_scope", Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if len(n.sent) != 1 || n.sent[0].spec.Title != "Not planned: Export to PDF" || n.sent[0].spec.Body != "Out of scope" {
		t.Errorf("notification = %+v", n.sent)
	}
	if len(e.sent) != 1 || e.sent[0].items[0].Reason != "Out of scope" {
		t.Errorf("email = %+v", e.sent)
	}
}

func TestMarkDuplicateTellsEachTesterOnce(t *testing.T) {
	repo := &fakeAdminRepo{
		rows: map[string]repository.FeedbackAdminRow{
			"a":    adminRow("a", "t1", "ann", models.FeedbackTypeBug, "Crash"),
			"b":    adminRow("b", "t1", "ann", models.FeedbackTypeBug, "Crash again"),
			"root": adminRow("root", "t2", "cat", models.FeedbackTypeBug, "The crash"),
		},
		changes: []repository.FeedbackChange{{ID: "a"}, {ID: "b"}},
	}
	a, n, e := newAdmin(repo)
	res, root, err := a.MarkDuplicate(t.Context(), []string{"a", "b"}, "root", false, admin)
	if err != nil {
		t.Fatal(err)
	}
	if root == nil || root.ID != "root" || len(res.Updated) != 2 {
		t.Errorf("root %v updated %d", root, len(res.Updated))
	}
	if len(n.sent) != 1 || n.sent[0].spec.Title != "Merged with a report from another tester" || len(e.sent) != 0 {
		t.Errorf("notifications %v emails %v", n.sent, e.sent)
	}
}

func TestAddMessage(t *testing.T) {
	rows := map[string]repository.FeedbackAdminRow{"a": adminRow("a", "t1", "ann", models.FeedbackTypeQuestion, "How do I export?")}

	repo := &fakeAdminRepo{rows: rows}
	a, n, _ := newAdmin(repo)
	if _, _, err := a.AddMessage(t.Context(), MessageInput{FeedbackID: "a", Body: "Use Settings → Export.", Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if repo.msg.AuthorLabel != "Serhii · Ogen team" || len(n.sent) != 1 || n.sent[0].spec.Title != "The Ogen team replied to “How do I export?”" {
		t.Errorf("reply: msg %+v, sent %v", repo.msg, n.sent)
	}

	repo = &fakeAdminRepo{rows: rows}
	a, n, _ = newAdmin(repo)
	if _, _, err := a.AddMessage(t.Context(), MessageInput{FeedbackID: "a", Body: "Repro on Safari", Internal: true, Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if repo.msg.AuthorLabel != "" || len(n.sent) != 0 {
		t.Errorf("note: msg %+v, sent %v", repo.msg, n.sent)
	}

	// A reply that closes the item is one notification, with the status.
	repo = &fakeAdminRepo{rows: rows}
	a, n, e := newAdmin(repo)
	if _, _, err := a.AddMessage(t.Context(), MessageInput{FeedbackID: "a", Body: "Answered in the docs.", NextStatus: models.FeedbackStatusDone, Actor: admin}); err != nil {
		t.Fatal(err)
	}
	if repo.got.To != models.FeedbackStatusDone || !repo.got.Notifying {
		t.Errorf("next = %+v", repo.got)
	}
	if len(n.sent) != 1 || n.sent[0].spec.Title != "Answered: How do I export?" || !strings.Contains(n.sent[0].spec.Body, "Answered in the docs.") {
		t.Errorf("sent = %v", n.sent)
	}
	if len(e.sent) != 1 || e.sent[0].items[0].Message != "Answered in the docs." {
		t.Errorf("emails = %+v", e.sent)
	}

	if _, _, err := a.AddMessage(t.Context(), MessageInput{FeedbackID: "a", Body: "  ", Actor: admin}); err == nil {
		t.Error("empty body accepted")
	}
}

func TestSetTagsAndLinksValidation(t *testing.T) {
	a, _, _ := newAdmin(&fakeAdminRepo{})
	for _, tags := range [][]string{{"Calendar"}, {"has space"}, {strings.Repeat("a", 33)}, {"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}} {
		if _, err := a.SetTags(t.Context(), "a", tags, admin); err == nil {
			t.Errorf("tags %v accepted", tags)
		}
	}
	if _, err := a.SetIssueLinks(t.Context(), []string{"a"}, nil, "merge", admin); err == nil {
		t.Error("unknown mode accepted")
	}
	if _, err := a.SetIssueLinks(t.Context(), []string{"a"}, []models.FeedbackIssueLink{{IssueID: "x"}}, repository.FeedbackLinksAdd, admin); err == nil {
		t.Error("link without a key accepted")
	}
	if _, err := a.SetIssueLinks(t.Context(), []string{"a"}, []models.FeedbackIssueLink{{IssueID: "x", Key: "CON-1", StateType: "done"}}, repository.FeedbackLinksAdd, admin); err == nil {
		t.Error("unknown state type accepted")
	}
}

func TestSignAs(t *testing.T) {
	cases := []struct {
		signAs string
		actor  Actor
		want   string
	}{
		{"", Actor{Name: "Serhii Herasymov"}, "Serhii · Ogen team"},
		{"{first_name} from Ogen", Actor{Email: "ann@ogen.app"}, "ann from Ogen"},
		{"{first_name} · Ogen team", Actor{}, "Ogen · Ogen team"},
	}
	for _, tc := range cases {
		if got := SignAs(tc.signAs, tc.actor); got != tc.want {
			t.Errorf("SignAs(%q, %+v) = %q, want %q", tc.signAs, tc.actor, got, tc.want)
		}
	}
	if ReasonLabel("works_as_intended") != "Works as intended" || ReasonLabel("other") != "other" {
		t.Error("reason labels")
	}
}
