package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// fakeBroadcasts holds one broadcast and moves it the way the repository
// does: only for its current run. beforeClaim runs just before a claim, to
// change the broadcast between a page's read and its claim.
type fakeBroadcasts struct {
	b           *models.EmailBroadcast
	beforeClaim func(b *models.EmailBroadcast)
}

func (f *fakeBroadcasts) Get(_ context.Context, id string) (*models.EmailBroadcast, error) {
	if f.b == nil || f.b.ID != id {
		return nil, sql.ErrNoRows
	}
	cp := *f.b
	return &cp, nil
}

func (f *fakeBroadcasts) ClaimPage(_ context.Context, id, run string, at time.Time, reach *models.BroadcastReach) (bool, error) {
	if f.beforeClaim != nil {
		f.beforeClaim(f.b)
	}
	switch {
	case f.b.ID != id || f.b.OutboxID != run:
		return false, nil
	case f.b.Status == models.BroadcastScheduled:
		f.b.Status, f.b.StartedAt = models.BroadcastSending, &at
		if f.b.ReachAtSend == nil {
			f.b.ReachAtSend = reach
		}
	case f.b.Status != models.BroadcastSending && f.b.Status != models.BroadcastSent:
		return false, nil
	}
	return true, nil
}

func (f *fakeBroadcasts) RecordPage(_ context.Context, id, run, cursor string, ids []string) ([]string, error) {
	if f.b.ID != id || f.b.OutboxID != run {
		return nil, repository.ErrBroadcastState
	}
	if f.b.PageCursor != nil && *f.b.PageCursor == cursor {
		return f.b.PageContacts, nil
	}
	if f.b.PageCursor != nil && cursor < *f.b.PageCursor {
		return nil, repository.ErrBroadcastState
	}
	f.b.Dispatched += len(ids)
	f.b.PageCursor, f.b.PageContacts = &cursor, ids
	return ids, nil
}

func (f *fakeBroadcasts) FinishSending(_ context.Context, id, run string, at time.Time) error {
	if f.b.ID == id && f.b.OutboxID == run && f.b.Status == models.BroadcastSending {
		f.b.Status, f.b.FinishedAt = models.BroadcastSent, &at
	}
	return nil
}

// fakeAudience reaches ids, in order.
type fakeAudience struct{ ids []string }

func (f *fakeAudience) ReachableIDs(_ context.Context, _, _, after string, limit int) ([]string, error) {
	i := 0
	if after != "" {
		i = slices.Index(f.ids, after) + 1
	}
	return f.ids[i:min(len(f.ids), i+limit)], nil
}

func (f *fakeAudience) BroadcastReach(context.Context, string, string) (models.BroadcastReach, error) {
	return models.BroadcastReach{Total: len(f.ids) + 7, Reachable: len(f.ids), Suppressed: 4, TopicOff: 3}, nil
}

func contactIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("c%04d", i)
	}
	return out
}

func scheduled() *fakeBroadcasts {
	return &fakeBroadcasts{b: &models.EmailBroadcast{
		ID: "b1", Name: "News", Topic: models.TopicProductUpdates, AudienceID: "a1",
		Status: models.BroadcastScheduled, OutboxID: "run1",
	}}
}

func dispatchStep(t *testing.T, p *BroadcastDispatchProcessor, task BroadcastDispatchTask) *StepDone {
	t.Helper()
	args, _ := json.Marshal(task)
	out, err := p.step(t.Context(), StepInput{Kind: BroadcastDispatchKind, Args: args})
	if err != nil || out.Done == nil {
		t.Fatalf("step = %+v, %v", out, err)
	}
	return out.Done
}

// sends splits a page's children into the emails' contacts and the next
// page.
func sends(t *testing.T, d *StepDone) (contacts, keys []string, next *BroadcastDispatchTask) {
	t.Helper()
	for _, c := range d.Enqueue {
		switch c.Kind {
		case SendEmailQueue:
			var s SendEmailTask
			if err := json.Unmarshal(c.Args, &s); err != nil {
				t.Fatal(err)
			}
			if s.BroadcastID != "b1" || s.TemplateKey != "broadcast" || s.EmailKind != models.EmailKindMarketing || s.Topic != models.TopicProductUpdates || s.Vars[VarBroadcastRun] != "run1" {
				t.Errorf("child email = %+v", s)
			}
			contacts, keys = append(contacts, s.ContactID), append(keys, s.IdempotencyKey)
		case BroadcastDispatchKind:
			next = &BroadcastDispatchTask{}
			if err := json.Unmarshal(c.Args, next); err != nil {
				t.Fatal(err)
			}
		default:
			t.Errorf("unexpected child %s", c.Kind)
		}
	}
	return contacts, keys, next
}

// TestBroadcastDispatchPaging sends an audience of 1,100 in pages of 500:
// every contact once, with a key of their own, and the broadcast sent when
// the last page is out. A page that runs again queues the same emails, so
// their keys stop a second send.
func TestBroadcastDispatchPaging(t *testing.T) {
	store, audience := scheduled(), &fakeAudience{ids: contactIDs(1100)}
	p := &BroadcastDispatchProcessor{Deps: BroadcastDeps{Store: store, Audiences: audience}}

	task := BroadcastDispatchTask{BroadcastID: "b1", RunID: "run1"}
	var all, keys []string
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("dispatch never finished")
		}
		first := dispatchStep(t, p, task)
		again := dispatchStep(t, p, task) // a retried page
		c1, k1, next := sends(t, first)
		c2, k2, _ := sends(t, again)
		if !slices.Equal(c1, c2) || !slices.Equal(k1, k2) {
			t.Fatalf("a retried page queued different emails")
		}
		all, keys = append(all, c1...), append(keys, k1...)
		if pages == 0 && store.b.Status != models.BroadcastSending {
			t.Errorf("after the first page status = %s", store.b.Status)
		}
		if next == nil {
			break
		}
		if next.RunID != "run1" || next.Cursor != c1[len(c1)-1] {
			t.Errorf("next page = %+v", next)
		}
		task = *next
	}
	if !slices.Equal(all, audience.ids) {
		t.Errorf("sent to %d contacts, want each of %d once", len(all), len(audience.ids))
	}
	slices.Sort(keys)
	if len(slices.Compact(keys)) != 1100 || !strings.HasPrefix(keys[0], "broadcast:b1:") {
		t.Errorf("keys aren't one per contact: %v…", keys[:2])
	}
	if store.b.Status != models.BroadcastSent || store.b.FinishedAt == nil {
		t.Errorf("after the last page = %+v", store.b)
	}
	if store.b.Dispatched != 1100 {
		t.Errorf("dispatched = %d, want 1100 with every page counted once", store.b.Dispatched)
	}
	if r := store.b.ReachAtSend; r == nil || r.Suppressed != 4 || r.TopicOff != 3 {
		t.Errorf("reach at send = %+v, want the audience's exclusions from the first page", r)
	}
}

// TestBroadcastDispatchRetryReusesItsPage changes the audience between two
// attempts of a page: the second queues the contacts the first recorded,
// ends at the same contact, and isn't counted again, so later pages count.
func TestBroadcastDispatchRetryReusesItsPage(t *testing.T) {
	store, audience := scheduled(), &fakeAudience{ids: contactIDs(600)}
	p := &BroadcastDispatchProcessor{Deps: BroadcastDeps{Store: store, Audiences: audience}}
	task := BroadcastDispatchTask{BroadcastID: "b1", RunID: "run1"}

	c1, _, next1 := sends(t, dispatchStep(t, p, task))
	audience.ids = audience.ids[10:] // ten contacts unsubscribe before the retry
	c2, _, next2 := sends(t, dispatchStep(t, p, task))
	if !slices.Equal(c1, c2) || next1 == nil || next2 == nil || *next1 != *next2 {
		t.Fatalf("the retry queued %d contacts and next %+v; the first attempt %d and %+v", len(c2), next2, len(c1), next1)
	}
	rest, _, last := sends(t, dispatchStep(t, p, *next1))
	if last != nil || len(rest) != 100 {
		t.Fatalf("the last page queued %d with next %+v, want the 100 after the first page", len(rest), last)
	}
	if store.b.Dispatched != 600 {
		t.Errorf("dispatched = %d, want 600: each page once", store.b.Dispatched)
	}

	// The first page run again after the second (a rescued job whose
	// children were queued) queues and counts nothing.
	d := dispatchStep(t, p, task)
	if d.Outcome != "skipped_superseded" || len(d.Enqueue) != 0 || store.b.Dispatched != 600 {
		t.Errorf("an earlier page run again: %s with %d children, dispatched %d", d.Outcome, len(d.Enqueue), store.b.Dispatched)
	}
}

func TestBroadcastDispatchSendsNothing(t *testing.T) {
	cases := map[string]struct {
		mutate func(b *models.EmailBroadcast)
		task   BroadcastDispatchTask
		want   string
	}{
		// A cancel clears the run and a new schedule starts another, so a
		// page of the cancelled run that still runs does nothing.
		"cancelled run": {func(b *models.EmailBroadcast) { b.Status, b.OutboxID = models.BroadcastDraft, "" }, BroadcastDispatchTask{BroadcastID: "b1", RunID: "run1"}, "skipped_superseded"},
		"rescheduled":   {func(b *models.EmailBroadcast) { b.OutboxID = "run2" }, BroadcastDispatchTask{BroadcastID: "b1", RunID: "run1"}, "skipped_superseded"},
		"stopped":       {func(b *models.EmailBroadcast) { b.Status = models.BroadcastStopped }, BroadcastDispatchTask{BroadcastID: "b1", Cursor: "c0499", RunID: "run1"}, "skipped_stopped"},
		"gone":          {nil, BroadcastDispatchTask{BroadcastID: "nope", RunID: "run1"}, "skipped_gone"},
	}
	t.Run("cancelled between the read and the claim", func(t *testing.T) {
		store := scheduled()
		store.beforeClaim = func(b *models.EmailBroadcast) { b.Status, b.OutboxID = models.BroadcastDraft, "" }
		p := &BroadcastDispatchProcessor{Deps: BroadcastDeps{Store: store, Audiences: &fakeAudience{ids: contactIDs(10)}}}
		d := dispatchStep(t, p, BroadcastDispatchTask{BroadcastID: "b1", RunID: "run1"})
		if d.Outcome != "skipped_superseded" || len(d.Enqueue) != 0 {
			t.Errorf("outcome %s with %d children, want superseded and none", d.Outcome, len(d.Enqueue))
		}
	})
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store := scheduled()
			if tc.mutate != nil {
				tc.mutate(store.b)
			}
			p := &BroadcastDispatchProcessor{Deps: BroadcastDeps{Store: store, Audiences: &fakeAudience{ids: contactIDs(10)}}}
			d := dispatchStep(t, p, tc.task)
			if d.Outcome != tc.want || len(d.Enqueue) != 0 {
				t.Errorf("outcome %s with %d children, want %s and none", d.Outcome, len(d.Enqueue), tc.want)
			}
		})
	}
}

// broadcastProcessor sends broadcast b to contact c through the send gate.
func broadcastProcessor(logs *fakeEmailLogRepo, b *models.EmailBroadcast, c *models.EmailContact) *SendEmailProcessor {
	p := topicProcessor(&fakeSender{id: "msg_1"}, logs, c)
	p.Deps.Broadcasts = &fakeBroadcasts{b: b}
	p.Deps.MarketingFrom = "Ogen <news@mail.ogen.test>"
	p.Deps.PostalAddress = "1 Main St"
	p.Deps.Contacts = &workspaceContacts{fakeContactRepo: p.Deps.Contacts.(*fakeContactRepo)}
	return p
}

// workspaceContacts adds the contact's workspaces to fakeContactRepo.
type workspaceContacts struct {
	*fakeContactRepo
}

func (w *workspaceContacts) Workspaces(_ context.Context, ids []string) (map[string][]repository.ContactWorkspace, error) {
	return map[string][]repository.ContactWorkspace{ids[0]: {
		{AccountID: ids[0], TenantName: "Gone Co", WorkspaceStatus: string(models.TenantStatusDeleted)},
		{AccountID: ids[0], TenantName: "Brightside Bakery", TierName: "Pro", WorkspaceStatus: "active"},
	}}, nil
}

const broadcastDoc = `[
 {"id":"p","type":"paragraph","content":[{"type":"text","text":"Hi "},{"type":"field","props":{"name":"first_name","fallback":"there"}},{"type":"text","text":" of "},{"type":"field","props":{"name":"workspace_name","fallback":"your team"}}]},
 {"id":"b","type":"button","props":{"label":"Open","href":"https://app.ogen.test"}}
]`

func sendingBroadcast() *models.EmailBroadcast {
	return &models.EmailBroadcast{
		ID: "b1", OutboxID: "run1", Name: "December news", Subject: "What’s new", PreviewText: "Pre", FromName: "Ogen news",
		Topic: models.TopicProductUpdates, Content: json.RawMessage(broadcastDoc), Status: models.BroadcastSending,
	}
}

func TestBroadcastEmailRendersForItsContact(t *testing.T) {
	logs := &fakeEmailLogRepo{}
	c := confirmedContact(nil)
	c.Name, c.AccountID = "Ada Lovelace", "a1"
	p := broadcastProcessor(logs, sendingBroadcast(), c)

	prep, err := p.Prepare(t.Context(), broadcastEmail(sendingBroadcast(), c.ID))
	if err != nil || prep == nil {
		t.Fatalf("prepare = %v, %v", prep, err)
	}
	m := prep.Message
	if m.To != c.Email || m.Subject != "What’s new" || m.From != `"Ogen news" <news@mail.ogen.test>` {
		t.Errorf("message = to %q subject %q from %q", m.To, m.Subject, m.From)
	}
	if !strings.Contains(m.Text, "Hi Ada of Brightside Bakery") {
		t.Errorf("personal fields not filled:\n%s", m.Text)
	}
	if !strings.Contains(m.HTML, "utm_campaign=december-news") || !strings.Contains(m.HTML, "1 Main St") {
		t.Error("links untagged or footer without the postal address")
	}
	unsub := m.Headers["List-Unsubscribe"]
	if !strings.Contains(unsub, "topic=product_updates") || !strings.Contains(unsub, "e="+emailLogID("broadcast:b1:c1")) {
		t.Errorf("List-Unsubscribe = %q, want the topic link naming this email", unsub)
	}
	if prep.Log.BroadcastID != "b1" || prep.Log.ContactID != "c1" || prep.Log.Topic != models.TopicProductUpdates {
		t.Errorf("log = %+v", prep.Log)
	}
}

func TestBroadcastEmailGates(t *testing.T) {
	off := map[string]models.TopicChoice{models.TopicProductUpdates: {On: false, Source: models.TopicChoiceLink}}
	cases := map[string]struct {
		status  models.BroadcastStatus
		topics  map[string]models.TopicChoice
		want    models.EmailLogStatus
		wantLog bool
	}{
		"stopped mid-send": {models.BroadcastStopped, nil, models.EmailLogSkippedStopped, true},
		"topic turned off": {models.BroadcastSending, off, models.EmailLogSkippedTopicOff, true},
		"another run":      {"rescheduled", nil, models.EmailLogSkippedStopped, true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := &fakeEmailLogRepo{}
			b := sendingBroadcast()
			b.Status = tc.status
			c := confirmedContact(tc.topics)
			email := broadcastEmail(b, c.ID)
			if tc.status == "rescheduled" {
				// Dispatched in run1; the broadcast is sending in run2 now.
				b.Status, b.OutboxID = models.BroadcastSending, "run2"
			}
			p := broadcastProcessor(logs, b, c)
			prep, err := p.Prepare(t.Context(), email)
			if err != nil || prep != nil {
				t.Fatalf("prepare = %v, %v; want it settled", prep, err)
			}
			if len(logs.rows) != 1 || logs.rows[0].Status != tc.want || logs.rows[0].BroadcastID != "b1" {
				t.Fatalf("logs = %+v, want one %s", logs.rows, tc.want)
			}
		})
	}
	t.Run("contact gone", func(t *testing.T) {
		logs := &fakeEmailLogRepo{}
		p := broadcastProcessor(logs, sendingBroadcast(), nil)
		prep, err := p.Prepare(t.Context(), broadcastEmail(sendingBroadcast(), "c-gone"))
		if err != nil || prep != nil {
			t.Fatalf("prepare = %v, %v", prep, err)
		}
		// Logged, so the broadcast's settled count reaches its dispatched one.
		// It names no contact: the deleted one can't be referenced.
		if len(logs.rows) != 1 || logs.rows[0].Status != models.EmailLogFailed || logs.rows[0].BroadcastID != "b1" || logs.rows[0].ContactID != "" {
			t.Fatalf("logs = %+v, want one failed row for the broadcast with no contact", logs.rows)
		}
	})
}

// TestBroadcastTestEmailNeverCounts sends a test: transactional, so no topic
// gate or one-click header, and logged without the broadcast.
func TestBroadcastTestEmailNeverCounts(t *testing.T) {
	logs := &fakeEmailLogRepo{}
	off := map[string]models.TopicChoice{models.TopicProductUpdates: {On: false, Source: models.TopicChoiceUser}}
	c := confirmedContact(off)
	b := sendingBroadcast()
	b.Status = models.BroadcastDraft
	p := broadcastProcessor(logs, b, c)
	test := SendEmailTask{
		ToEmail: c.Email, TemplateKey: "broadcast", EmailKind: models.EmailKindTransactional,
		IdempotencyKey: BroadcastTestKey("b1", 1), Vars: map[string]string{VarBroadcastID: "b1"},
	}
	if err := p.Process(t.Context(), test); err != nil {
		t.Fatal(err)
	}
	if len(logs.rows) != 1 || logs.rows[0].Status != models.EmailLogSent || logs.rows[0].BroadcastID != "" {
		t.Fatalf("logs = %+v, want one sent with no broadcast", logs.rows)
	}
	prep, _ := p.Prepare(t.Context(), test)
	if _, ok := prep.Message.Headers["List-Unsubscribe"]; ok {
		t.Error("a test email carries the one-click unsubscribe header")
	}
	if !strings.Contains(prep.Message.HTML, "Unsubscribe from Product updates") {
		t.Error("the test email's footer isn't the real one")
	}
}
