package handlers

import (
	"context"
	"database/sql"
	"maps"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

// memTopics, memContacts and memSuppressions back a real marketing.Service
// in memory.
type memTopics struct{ list []models.EmailTopic }

func (m *memTopics) List(_ context.Context, includeArchived bool) ([]models.EmailTopic, error) {
	var out []models.EmailTopic
	for _, t := range m.list {
		if includeArchived || t.Active() {
			out = append(out, t)
		}
	}
	return out, nil
}
func (m *memTopics) Get(_ context.Context, key string) (*models.EmailTopic, error) {
	for i := range m.list {
		if m.list[i].Key == key {
			return &m.list[i], nil
		}
	}
	return nil, sql.ErrNoRows
}
func (m *memTopics) Create(context.Context, *models.EmailTopic) error { return nil }
func (m *memTopics) Update(context.Context, *models.EmailTopic) error { return nil }
func (m *memTopics) Archive(context.Context, string, time.Time) error { return nil }

type memContacts struct {
	repository.EmailContactRepository
	list []*models.EmailContact
	supp *memSuppressions
}

func (m *memContacts) GetByID(_ context.Context, id string) (*models.EmailContact, error) {
	for _, c := range m.list {
		if c.ID == id {
			return c, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (m *memContacts) GetByEmail(_ context.Context, addr string) (*models.EmailContact, error) {
	for _, c := range m.list {
		if c.Email == repository.NormalizeEmail(addr) {
			return c, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (m *memContacts) ForAccount(_ context.Context, accountID string) (*models.EmailContact, error) {
	for _, c := range m.list {
		if c.AccountID == accountID {
			return c, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (m *memContacts) Confirm(_ context.Context, id, address string, at time.Time) error {
	c, err := m.GetByID(context.Background(), id)
	if err != nil {
		return err
	}
	if c.Email != repository.NormalizeEmail(address) {
		return sql.ErrNoRows
	}
	if c.ConfirmedAt == nil {
		c.ConfirmedAt = &at
	}
	return nil
}
func (m *memContacts) ChooseTopics(_ context.Context, id string, choices, lift map[string]models.TopicChoice) (bool, error) {
	c, err := m.GetByID(context.Background(), id)
	if err != nil {
		return false, err
	}
	lifted := lift != nil && m.supp.m[c.Email][models.EmailSuppressionScopeMarketing]
	if lifted {
		delete(m.supp.m[c.Email], models.EmailSuppressionScopeMarketing)
		maps.Copy(c.Topics, lift)
	}
	maps.Copy(c.Topics, choices)
	return lifted, nil
}

type memSuppressions struct {
	repository.EmailSuppressionRepository
	m map[string]map[models.EmailSuppressionScope]bool
}

func (m *memSuppressions) Upsert(_ context.Context, s *models.EmailSuppression) error {
	addr := repository.NormalizeEmail(s.Email)
	if m.m[addr] == nil {
		m.m[addr] = map[models.EmailSuppressionScope]bool{}
	}
	m.m[addr][s.Scope] = true
	return nil
}
func (m *memSuppressions) IsSuppressed(context.Context, string, models.EmailKind) (bool, error) {
	return false, nil
}
func (m *memSuppressions) RemoveMarketing(_ context.Context, addr string) error {
	delete(m.m[repository.NormalizeEmail(addr)], models.EmailSuppressionScopeMarketing)
	return nil
}
func (m *memSuppressions) Standing(_ context.Context, addr string) (repository.SuppressionStanding, error) {
	set := m.m[repository.NormalizeEmail(addr)]
	return repository.SuppressionStanding{Marketing: set[models.EmailSuppressionScopeMarketing], All: set[models.EmailSuppressionScopeAll]}, nil
}

type fakeMemberships struct {
	fakeReportPrefs
	owned []repository.ReportMembership
}

func (f *fakeMemberships) OwnerMemberships(context.Context, string) ([]repository.ReportMembership, error) {
	out := make([]repository.ReportMembership, 0, len(f.owned))
	for _, m := range f.owned {
		m.OptedOut = f.out[m.UserID]
		out = append(out, m)
	}
	return out, nil
}

const prefsAddress = "ann@example.com"

type prefsFixture struct {
	app     *fiber.App
	contact *models.EmailContact
	supp    *memSuppressions
	weekly  *fakeMemberships
}

// newPrefsFixture is Ann: account a1, owner of t1 (membership u1) and a
// member of t2 (membership u2, the active one when member is true).
func newPrefsFixture(member bool) *prefsFixture {
	now := time.Now()
	f := &prefsFixture{
		contact: &models.EmailContact{ID: "c1", Email: prefsAddress, AccountID: "a1", Source: models.ContactSourceAccount, ConfirmedAt: &now, Topics: map[string]models.TopicChoice{}},
		supp:    &memSuppressions{m: map[string]map[models.EmailSuppressionScope]bool{}},
		weekly: &fakeMemberships{
			fakeReportPrefs: fakeReportPrefs{out: map[string]bool{"u1": false, "u2": false}},
			owned:           []repository.ReportMembership{{UserID: "u1", TenantID: "t1", TenantName: "Acme"}},
		},
	}
	topics := &memTopics{list: []models.EmailTopic{
		{Key: models.TopicProductUpdates, Name: "Product updates", SubscribeNew: true, Position: 1},
		{Key: models.TopicTipsOnboarding, Name: "Tips & onboarding", SubscribeNew: true, Position: 2},
		{Key: models.TopicOffersEvents, Name: "Offers & events", Position: 3},
	}}
	svc := marketing.New(nil, topics, &memContacts{list: []*models.EmailContact{f.contact}, supp: f.supp}, f.supp)
	session := &models.Session{AccountID: "a1", UserID: "u1", TenantID: "t1"}
	if member {
		session.UserID, session.TenantID = "u2", "t2"
	}
	auth := func(c *fiber.Ctx) error {
		c.Locals("session", session)
		return c.Next()
	}
	secret := func(context.Context) (string, error) { return "link-secret", nil }
	f.app = fiber.New()
	NewEmailHandler(svc, secret).Register(f.app)
	NewEmailPreferencesHandler(svc, f.weekly, secret, auth).Register(f.app)
	return f
}

func (f *prefsFixture) on(key string) bool {
	ch, ok := f.contact.Topics[key]
	return ok && ch.On
}

func (f *prefsFixture) unsubscribedAll() bool {
	return f.supp.m[prefsAddress][models.EmailSuppressionScopeMarketing]
}

func topicLink(topic string) string {
	tok := email.SignScoped("link-secret", email.TopicScope(topic), prefsAddress, time.Now())
	return "token=" + url.QueryEscape(tok) + "&topic=" + topic + "&e=elabc123"
}

func TestTopicUnsubscribeLink(t *testing.T) {
	f := newPrefsFixture(false)
	q := topicLink(models.TopicProductUpdates)

	// The link only asks.
	code, body := doReq(t, f.app, "GET", "/api/email/unsubscribe?"+q, "", "")
	if code != 200 || !strings.Contains(body, "Unsubscribe from Product updates?") || len(f.contact.Topics) != 0 {
		t.Fatalf("GET: %d %v", code, f.contact.Topics)
	}
	if !strings.Contains(body, "/api/email/preferences?token=") {
		t.Error("confirm page has no link to the preferences page")
	}

	code, body = doReq(t, f.app, "POST", "/api/email/unsubscribe/confirm", q, fiber.MIMEApplicationForm)
	ch := f.contact.Topics[models.TopicProductUpdates]
	if code != 200 || ch.On || ch.Source != models.TopicChoiceLink || ch.EmailLogID != "elabc123" {
		t.Fatalf("confirm: %d %+v", code, ch)
	}
	if !strings.Contains(body, `action="/api/email/resubscribe"`) || f.unsubscribedAll() {
		t.Fatalf("confirm should offer an undo and touch only the topic: %s", body)
	}
	if _, ok := f.contact.Topics[models.TopicTipsOnboarding]; ok {
		t.Error("another topic changed")
	}

	if code, _ = doReq(t, f.app, "POST", "/api/email/resubscribe", q, fiber.MIMEApplicationForm); code != 200 || !f.on(models.TopicProductUpdates) {
		t.Fatalf("undo: %d %+v", code, f.contact.Topics)
	}

	// RFC 8058 one-click turns the topic off too.
	if code, _ = doReq(t, f.app, "POST", "/api/email/unsubscribe?"+q, "List-Unsubscribe=One-Click", fiber.MIMEApplicationForm); code != 200 || f.on(models.TopicProductUpdates) {
		t.Fatalf("one-click: %d %+v", code, f.contact.Topics)
	}
}

func TestTopicUnsubscribeRejectsForeignTokens(t *testing.T) {
	f := newPrefsFixture(false)
	// A Tips token can't turn off Product updates.
	tok := url.QueryEscape(email.SignScoped("link-secret", email.TopicScope(models.TopicTipsOnboarding), prefsAddress, time.Now()))
	if code, _ := doReq(t, f.app, "POST", "/api/email/unsubscribe?token="+tok+"&topic="+models.TopicProductUpdates, "", ""); code != 400 {
		t.Fatalf("cross-topic token: %d", code)
	}
	// A topic token without its topic isn't an address token.
	if code, _ := doReq(t, f.app, "POST", "/api/email/unsubscribe?token="+tok, "", ""); code != 400 || f.unsubscribedAll() {
		t.Fatalf("topic token as address token: %d", code)
	}
}

func TestLegacyUnsubscribeLinkUnsubscribesFromAll(t *testing.T) {
	f := newPrefsFixture(false)
	tok := url.QueryEscape(email.SignUnsubscribe("link-secret", prefsAddress, time.Now()))
	if code, _ := doReq(t, f.app, "POST", "/api/email/unsubscribe?token="+tok, "", ""); code != 200 || !f.unsubscribedAll() {
		t.Fatalf("old link: %d", code)
	}
	if code, _ := doReq(t, f.app, "POST", "/api/email/resubscribe", "token="+tok, fiber.MIMEApplicationForm); code != 200 || f.unsubscribedAll() {
		t.Fatalf("old resubscribe: %d", code)
	}
}

func TestHostedPreferencesPage(t *testing.T) {
	f := newPrefsFixture(false)
	tok := url.QueryEscape(email.SignUnsubscribe("link-secret", prefsAddress, time.Now()))

	code, body := doReq(t, f.app, "GET", "/api/email/preferences?token="+tok, "", "")
	for _, want := range []string{`name="topic_product_updates" checked`, `name="topic_offers_events" style`, `name="weekly_u1" checked`, "Weekly report: Acme", "Unsubscribe from all"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if code != 200 || strings.Contains(body, "weekly_u2") {
		t.Fatalf("GET: %d (a member's workspace must not be listed)", code)
	}

	// Save: Product updates stays, Tips off, Offers on, the report off. A
	// forged weekly box for someone else's membership is ignored.
	form := "token=" + tok + "&action=save&topic_product_updates=on&topic_offers_events=on&weekly_u2=on"
	if code, body = doReq(t, f.app, "POST", "/api/email/preferences", form, fiber.MIMEApplicationForm); code != 200 || !strings.Contains(body, "saved") {
		t.Fatalf("save: %d", code)
	}
	if f.on(models.TopicTipsOnboarding) || !f.on(models.TopicOffersEvents) || !f.weekly.out["u1"] {
		t.Fatalf("save applied %+v weekly=%v", f.contact.Topics, f.weekly.out)
	}
	if _, ok := f.contact.Topics[models.TopicProductUpdates]; ok {
		t.Error("an unchanged topic was recorded as a choice")
	}

	form = "token=" + tok + "&action=unsubscribe_all"
	if code, body = doReq(t, f.app, "POST", "/api/email/preferences", form, fiber.MIMEApplicationForm); code != 200 || !f.unsubscribedAll() {
		t.Fatalf("unsubscribe all: %d", code)
	}
	if strings.Contains(body, `name="topic_product_updates" checked`) {
		t.Error("after unsubscribing from all, no topic should show as on")
	}
}

func TestMeEmailPreferences(t *testing.T) {
	f := newPrefsFixture(false)
	code, body := doReq(t, f.app, "GET", "/api/me/email-preferences", "", "")
	if code != 200 || !strings.Contains(body, `"key":"product_updates","name":"Product updates","description":"","subscribed":true`) ||
		!strings.Contains(body, `events","description":"","subscribed":false}]`) ||
		!strings.Contains(body, `"weekly_report":true,"delivery_blocked":false`) {
		t.Fatalf("get: %d %s", code, body)
	}

	// Unsubscribed from everything, turning one topic on leaves the rest off.
	f.supp.m[prefsAddress] = map[models.EmailSuppressionScope]bool{models.EmailSuppressionScopeMarketing: true}
	code, body = doReq(t, f.app, "PATCH", "/api/me/email-preferences", `{"topics":{"offers_events":true},"weekly_report":false}`, fiber.MIMEApplicationJSON)
	if code != 200 || f.unsubscribedAll() || !f.on(models.TopicOffersEvents) || f.on(models.TopicProductUpdates) || f.on(models.TopicTipsOnboarding) || !f.weekly.out["u1"] {
		t.Fatalf("patch: %d %s %+v", code, body, f.contact.Topics)
	}
	// Turning every topic on lifts it too, though nothing is left to turn off.
	f.supp.m[prefsAddress][models.EmailSuppressionScopeMarketing] = true
	all := `{"topics":{"product_updates":true,"tips_onboarding":true,"offers_events":true}}`
	if code, body = doReq(t, f.app, "PATCH", "/api/me/email-preferences", all, fiber.MIMEApplicationJSON); code != 200 || f.unsubscribedAll() || strings.Contains(body, `"subscribed":false`) {
		t.Fatalf("all on: %d %s", code, body)
	}
	if code, _ = doReq(t, f.app, "PATCH", "/api/me/email-preferences", `{"topics":{"nope":true}}`, fiber.MIMEApplicationJSON); code != 400 {
		t.Fatalf("unknown topic: %d", code)
	}

	f.supp.m[prefsAddress][models.EmailSuppressionScopeAll] = true
	if _, body = doReq(t, f.app, "GET", "/api/me/email-preferences", "", ""); !strings.Contains(body, `"delivery_blocked":true`) {
		t.Fatalf("blocked: %s", body)
	}
}

func TestMeEmailPreferencesForAMember(t *testing.T) {
	f := newPrefsFixture(true)
	code, body := doReq(t, f.app, "GET", "/api/me/email-preferences", "", "")
	if code != 200 || !strings.Contains(body, `"weekly_report":null`) {
		t.Fatalf("get: %d %s", code, body)
	}
	if code, _ = doReq(t, f.app, "PATCH", "/api/me/email-preferences", `{"weekly_report":false}`, fiber.MIMEApplicationJSON); code != 200 || f.weekly.out["u2"] {
		t.Fatalf("a member's weekly switch must be ignored: %d", code)
	}
}

// TestTopicLinkForAGoneContact checks an old topic link for an address that
// is no longer a contact: unsubscribing falls back to everything, and its
// Undo lifts that again.
func TestTopicLinkForAGoneContact(t *testing.T) {
	f := newPrefsFixture(false)
	tok := email.SignScoped("link-secret", email.TopicScope(models.TopicProductUpdates), "old@example.com", time.Now())
	q := "token=" + url.QueryEscape(tok) + "&topic=" + models.TopicProductUpdates
	gone := func() bool { return f.supp.m["old@example.com"][models.EmailSuppressionScopeMarketing] }

	code, body := doReq(t, f.app, "POST", "/api/email/unsubscribe/confirm", q, fiber.MIMEApplicationForm)
	if code != 200 || !gone() || !strings.Contains(body, `action="/api/email/resubscribe"`) {
		t.Fatalf("unsubscribe: %d suppressed=%v", code, gone())
	}
	if code, _ = doReq(t, f.app, "POST", "/api/email/resubscribe", q, fiber.MIMEApplicationForm); code != 200 || gone() {
		t.Fatalf("undo: %d suppressed=%v", code, gone())
	}
}

func TestConfirmImportedContact(t *testing.T) {
	f := newPrefsFixture(false)
	f.contact.ConfirmedAt = nil
	confirmToken := func(id, address string) string {
		return url.QueryEscape(email.SignScoped("link-secret", email.ScopeContactConfirm, email.ContactConfirmSubject(id, address), time.Now()))
	}
	tok := confirmToken("c1", prefsAddress)

	code, body := doReq(t, f.app, "GET", "/api/email/confirm?token="+tok, "", "")
	if code != 200 || !strings.Contains(body, `action="/api/email/confirm"`) || f.contact.Confirmed() {
		t.Fatalf("GET: %d confirmed=%v", code, f.contact.Confirmed())
	}
	code, body = doReq(t, f.app, "POST", "/api/email/confirm", "token="+tok, fiber.MIMEApplicationForm)
	if code != 200 || !f.contact.Confirmed() || !strings.Contains(body, "/api/email/preferences?token=") {
		t.Fatalf("POST: %d confirmed=%v", code, f.contact.Confirmed())
	}

	// An unsubscribe token isn't a confirmation, and a gone contact is an
	// invalid link.
	unsub := url.QueryEscape(email.SignUnsubscribe("link-secret", "c1", time.Now()))
	if code, _ = doReq(t, f.app, "POST", "/api/email/confirm", "token="+unsub, fiber.MIMEApplicationForm); code != 400 {
		t.Fatalf("foreign token: %d", code)
	}
	gone := confirmToken("nope", prefsAddress)
	if code, _ = doReq(t, f.app, "POST", "/api/email/confirm", "token="+gone, fiber.MIMEApplicationForm); code != 400 {
		t.Fatalf("gone contact: %d", code)
	}

	// A link sent before the contact's address changed confirms nothing and
	// links to no preferences.
	f.contact.ConfirmedAt = nil
	old := confirmToken("c1", "before@x.test")
	if code, body = doReq(t, f.app, "POST", "/api/email/confirm", "token="+old, fiber.MIMEApplicationForm); code != 400 || f.contact.Confirmed() || strings.Contains(body, "/api/email/preferences?token=") {
		t.Fatalf("old address: %d confirmed=%v", code, f.contact.Confirmed())
	}
}
