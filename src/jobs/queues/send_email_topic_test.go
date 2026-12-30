package queues

import (
	"context"
	"database/sql"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakeTopicRepo struct{ m map[string]*models.EmailTopic }

func seededTopics() *fakeTopicRepo {
	return &fakeTopicRepo{m: map[string]*models.EmailTopic{
		models.TopicProductUpdates: {Key: models.TopicProductUpdates, Name: "Product updates", SubscribeNew: true},
		models.TopicTipsOnboarding: {Key: models.TopicTipsOnboarding, Name: "Tips & onboarding", SubscribeNew: true},
		models.TopicOffersEvents:   {Key: models.TopicOffersEvents, Name: "Offers & events"},
	}}
}

func (f *fakeTopicRepo) List(context.Context, bool) ([]models.EmailTopic, error) { return nil, nil }
func (f *fakeTopicRepo) Get(_ context.Context, key string) (*models.EmailTopic, error) {
	if t, ok := f.m[key]; ok {
		return t, nil
	}
	return nil, sql.ErrNoRows
}
func (f *fakeTopicRepo) Create(context.Context, *models.EmailTopic) error { return nil }
func (f *fakeTopicRepo) Update(context.Context, *models.EmailTopic) error { return nil }
func (f *fakeTopicRepo) Archive(context.Context, string, time.Time) error { return nil }

// fakeContactRepo implements the reads the send gate makes; the embedded
// interface panics on anything else.
type fakeContactRepo struct {
	repository.EmailContactRepository
	byEmail map[string]*models.EmailContact
}

func (f *fakeContactRepo) GetByID(_ context.Context, id string) (*models.EmailContact, error) {
	for _, c := range f.byEmail {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (f *fakeContactRepo) GetByEmail(_ context.Context, addr string) (*models.EmailContact, error) {
	if c, ok := f.byEmail[repository.NormalizeEmail(addr)]; ok {
		return c, nil
	}
	return nil, sql.ErrNoRows
}
func (f *fakeContactRepo) ChooseTopics(context.Context, string, map[string]models.TopicChoice, map[string]models.TopicChoice) (bool, error) {
	return false, nil
}
func (f *fakeContactRepo) ForAccount(context.Context, string) (*models.EmailContact, error) {
	return nil, sql.ErrNoRows
}

// topicProcessor is newProcessor with the contact gate wired. The test user's
// address is ada@example.com.
func topicProcessor(sender email.Sender, logs *fakeEmailLogRepo, contact *models.EmailContact) *SendEmailProcessor {
	p := newProcessor(sender, newFakeSuppRepo(), logs, "<p>[[ .UnsubscribeURL ]]</p>")
	contacts := &fakeContactRepo{byEmail: map[string]*models.EmailContact{}}
	if contact != nil {
		contacts.byEmail[contact.Email] = contact
	}
	p.Deps.Contacts = contacts
	p.Deps.Topics = seededTopics()
	return p
}

func confirmedContact(topics map[string]models.TopicChoice) *models.EmailContact {
	now := time.Now()
	return &models.EmailContact{ID: "c1", Email: repository.NormalizeEmail(testUser().Email), Source: models.ContactSourceAccount, ConfirmedAt: &now, Topics: topics}
}

func TestSendEmailTopicGate(t *testing.T) {
	off := map[string]models.TopicChoice{models.TopicTipsOnboarding: {On: false, Source: models.TopicChoiceUser}}
	pending := confirmedContact(nil)
	pending.ConfirmedAt = nil
	cases := []struct {
		name    string
		contact *models.EmailContact
		task    SendEmailTask
		want    models.EmailLogStatus
	}{
		{"no contact row gets the defaults", nil, task("drip_day2", models.EmailKindMarketing), models.EmailLogSent},
		{"tips off stops the drip", confirmedContact(off), task("drip_day2", models.EmailKindMarketing), models.EmailLogSkippedTopicOff},
		{"tips off leaves product updates", confirmedContact(off), withTopic(task("drip_day2", models.EmailKindMarketing), models.TopicProductUpdates), models.EmailLogSent},
		{"an opt-in topic is off without a choice", confirmedContact(nil), withTopic(task("drip_day2", models.EmailKindMarketing), models.TopicOffersEvents), models.EmailLogSkippedTopicOff},
		{"an unknown topic is off", confirmedContact(nil), withTopic(task("drip_day2", models.EmailKindMarketing), "gone"), models.EmailLogSkippedTopicOff},
		{"an unconfirmed import gets no marketing", pending, task("drip_day2", models.EmailKindMarketing), models.EmailLogSkippedUnconfirmed},
		{"transactional mail ignores topics", confirmedContact(off), task("welcome", models.EmailKindTransactional), models.EmailLogSent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := &fakeSender{id: "m"}
			logs := &fakeEmailLogRepo{}
			if err := topicProcessor(sender, logs, tc.contact).Process(t.Context(), tc.task); err != nil {
				t.Fatalf("process: %v", err)
			}
			if len(logs.rows) != 1 || logs.rows[0].Status != tc.want {
				t.Fatalf("logs = %+v, want one %s", logs.rows, tc.want)
			}
			if sent := len(sender.sent) == 1; sent != (tc.want == models.EmailLogSent) {
				t.Fatalf("sent %d emails for status %s", len(sender.sent), tc.want)
			}
			if tc.contact != nil && tc.task.EmailKind == models.EmailKindMarketing && logs.rows[0].ContactID != "c1" {
				t.Errorf("log contact = %q, want c1", logs.rows[0].ContactID)
			}
		})
	}
}

func withTopic(t SendEmailTask, topic string) SendEmailTask {
	t.Topic = topic
	return t
}

// TestSendEmailTopicLink checks a topic email's unsubscribe link: signed for
// the topic only, naming the email it is in, and that email is logged under
// the id the link names.
func TestSendEmailTopicLink(t *testing.T) {
	sender := &fakeSender{id: "m"}
	logs := &fakeEmailLogRepo{}
	tk := withTopic(task("drip_day2", models.EmailKindMarketing), models.TopicProductUpdates)
	if err := topicProcessor(sender, logs, nil).Process(t.Context(), tk); err != nil {
		t.Fatalf("process: %v", err)
	}
	header := sender.sent[0].Headers["List-Unsubscribe"]
	u, err := url.Parse(strings.Trim(header, "<>"))
	if err != nil {
		t.Fatalf("parse %q: %v", header, err)
	}
	q := u.Query()
	if q.Get("topic") != models.TopicProductUpdates {
		t.Errorf("topic = %q", q.Get("topic"))
	}
	if want := emailLogID(tk.IdempotencyKey); q.Get("e") != want || logs.rows[0].ID != want {
		t.Errorf("e = %q, log id = %q, want %q", q.Get("e"), logs.rows[0].ID, want)
	}
	if logs.rows[0].Topic != models.TopicProductUpdates {
		t.Errorf("log topic = %q", logs.rows[0].Topic)
	}
	addr, err := email.VerifyScoped("link-secret", email.TopicScope(models.TopicProductUpdates), q.Get("token"), time.Now())
	if err != nil || addr != repository.NormalizeEmail(testUser().Email) {
		t.Fatalf("verify = %q, %v", addr, err)
	}
	if _, err := email.VerifyUnsubscribe("link-secret", q.Get("token"), time.Now()); err == nil {
		t.Error("a topic token must not unsubscribe the whole address")
	}
	if _, err := email.VerifyScoped("link-secret", email.TopicScope(models.TopicTipsOnboarding), q.Get("token"), time.Now()); err == nil {
		t.Error("a topic token must not verify for another topic")
	}
}

// TestSendEmailTopicSurvivesTheOutbox checks contact_id and topic ride the
// jobs.v1 args to river-service and back.
func TestSendEmailTopicSurvivesTheOutbox(t *testing.T) {
	in := withTopic(task("drip_day2", models.EmailKindMarketing), models.TopicProductUpdates)
	in.ContactID = "c1"
	m, err := SendEmailArgs(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := SendEmailTaskFromArgs(m)
	if err != nil {
		t.Fatal(err)
	}
	if out.ContactID != "c1" || out.Topic != models.TopicProductUpdates {
		t.Fatalf("round trip = %+v", out)
	}
}

// TestSendContactConfirm checks the confirmation email carries a link signed
// for its contact.
func TestSendContactConfirm(t *testing.T) {
	sender := &fakeSender{id: "m"}
	logs := &fakeEmailLogRepo{}
	p := topicProcessor(sender, logs, nil)
	p.Deps.Templates = &fakeTemplateRepo{m: map[string]*models.EmailTemplate{
		templates.KeyContactConfirm: {Key: templates.KeyContactConfirm, Subject: "Confirm", HTML: "<a href=\"[[ .ConfirmURL ]]\">x</a>", Text: "[[ .ConfirmURL ]]"},
	}}
	tk := SendEmailTask{ToEmail: "new@x.test", ContactID: "c9", TemplateKey: templates.KeyContactConfirm, EmailKind: models.EmailKindTransactional, IdempotencyKey: "contact_confirm:c9"}
	if err := p.Process(t.Context(), tk); err != nil {
		t.Fatal(err)
	}
	link, ok := strings.CutPrefix(sender.sent[0].Text, "https://app.example/api/email/confirm?token=")
	if !ok {
		t.Fatalf("text = %q", sender.sent[0].Text)
	}
	tok, _ := url.QueryUnescape(link)
	if subject, err := email.VerifyScoped("link-secret", email.ScopeContactConfirm, tok, time.Now()); err != nil || subject != email.ContactConfirmSubject("c9", "new@x.test") {
		t.Fatalf("verify = %q, %v", subject, err)
	}

	// Without a contact the link can't be built: a terminal failure.
	tk.ContactID, tk.IdempotencyKey = "", "contact_confirm:none"
	if err := p.Process(t.Context(), tk); err != nil || logs.rows[len(logs.rows)-1].Status != models.EmailLogFailed {
		t.Fatalf("no contact: %v %+v", err, logs.rows)
	}
}
