package repository_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func draft(id string) *models.EmailBroadcast {
	return &models.EmailBroadcast{
		ID: id, Name: "What’s new", Subject: "News", Topic: models.TopicProductUpdates,
		Content: json.RawMessage(`[]`), ContentVersion: 1, Status: models.BroadcastDraft, CreatedBy: "op@ogen.test",
	}
}

func TestEmailBroadcastLifecycle(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	repo := repository.NewEmailBroadcastRepository(db)
	b := draft("b1")
	if err := repo.Create(ctx, b); err != nil {
		t.Fatal(err)
	}

	b.Subject = "Edited"
	if err := repo.UpdateDraft(ctx, b); err != nil {
		t.Fatalf("update draft: %v", err)
	}

	enqueued := 0
	at := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	got, err := repo.Schedule(ctx, "b1", "run1", "op@ogen.test", at, pass, func(context.Context, *sql.Tx) error { enqueued++; return nil })
	if err != nil || got.Status != models.BroadcastScheduled || got.OutboxID != "run1" || !got.ScheduledAt.Equal(at) {
		t.Fatalf("schedule = %+v, %v", got, err)
	}
	if enqueued != 1 {
		t.Errorf("enqueue ran %d times", enqueued)
	}
	if err := repo.UpdateDraft(ctx, b); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("editing a scheduled broadcast: %v", err)
	}
	if err := repo.DeleteDraft(ctx, "b1"); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("deleting a scheduled broadcast: %v", err)
	}
	if _, err := repo.Schedule(ctx, "b1", "run2", "", at, pass, noJobs); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("scheduling twice: %v", err)
	}

	var withdrawn string
	got, err = repo.Cancel(ctx, "b1", "op@ogen.test", func(_ context.Context, _ *sql.Tx, id string) error { withdrawn = id; return nil })
	if err != nil || got.Status != models.BroadcastDraft || got.OutboxID != "" || got.ScheduledAt != nil {
		t.Fatalf("cancel = %+v, %v", got, err)
	}
	if withdrawn != "run1" {
		t.Errorf("withdrew %q, want run1", withdrawn)
	}

	// A failed enqueue, or a check that refuses, leaves the draft as it was.
	boom := errors.New("outbox down")
	if _, err := repo.Schedule(ctx, "b1", "run2", "", at, pass, func(context.Context, *sql.Tx) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("schedule with failing enqueue: %v", err)
	}
	notReady := errors.New("no subject")
	var checked string
	refuse := func(_ context.Context, b *models.EmailBroadcast) error { checked = b.Subject; return notReady }
	if _, err := repo.Schedule(ctx, "b1", "run2", "", at, refuse, noJobs); !errors.Is(err, notReady) {
		t.Fatalf("schedule with a refusing check: %v", err)
	}
	if checked != "Edited" {
		t.Errorf("the check saw subject %q, want the locked row's", checked)
	}
	if cur, _ := repo.Get(ctx, "b1"); cur.Status != models.BroadcastDraft {
		t.Fatalf("a failed schedule left status %s", cur.Status)
	}

	if _, err := repo.Schedule(ctx, "b1", "run3", "", at, pass, noJobs); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if ok, err := repo.ClaimPage(ctx, "b1", "run1", now, nil); err != nil || ok {
		t.Fatalf("a page of an old run claimed = %v, %v", ok, err)
	}
	if cur, _ := repo.Get(ctx, "b1"); cur.Status != models.BroadcastScheduled {
		t.Fatalf("a page of an old run started the send: %s", cur.Status)
	}
	reach := &models.BroadcastReach{Total: 10, Reachable: 7, Suppressed: 2, TopicOff: 1}
	if ok, err := repo.ClaimPage(ctx, "b1", "run3", now, reach); err != nil || !ok {
		t.Fatalf("the first page's claim = %v, %v", ok, err)
	}
	// A later page keeps the first page's reach.
	if ok, err := repo.ClaimPage(ctx, "b1", "run3", now, &models.BroadcastReach{Total: 99}); err != nil || !ok {
		t.Fatalf("a later page's claim = %v, %v", ok, err)
	}
	// The first page runs twice and the audience changes in between: the
	// second attempt gets the first one's contacts and isn't counted.
	if got, err := repo.RecordPage(ctx, "b1", "run3", "", []string{"c1", "c2"}); err != nil || !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("first page = %v, %v", got, err)
	}
	if got, err := repo.RecordPage(ctx, "b1", "run3", "", []string{"c1", "c2", "c9"}); err != nil || !slices.Equal(got, []string{"c1", "c2"}) {
		t.Fatalf("the first page again = %v, %v; want the contacts it recorded", got, err)
	}
	if got, err := repo.RecordPage(ctx, "b1", "run3", "c2", []string{"c3"}); err != nil || !slices.Equal(got, []string{"c3"}) {
		t.Fatalf("second page = %v, %v", got, err)
	}
	if _, err := repo.RecordPage(ctx, "b1", "run1", "c3", []string{"c4"}); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("a page of an old run recorded: %v", err)
	}
	// The first page run again after the second was recorded (a rescued job
	// whose children were queued) records and counts nothing.
	if _, err := repo.RecordPage(ctx, "b1", "run3", "", []string{"c1", "c2"}); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("an earlier page run again: %v", err)
	}
	if err := repo.FinishSending(ctx, "b1", "run3", now); err != nil {
		t.Fatal(err)
	}
	cur, _ := repo.Get(ctx, "b1")
	if cur.Status != models.BroadcastSent || cur.StartedAt == nil || cur.FinishedAt == nil {
		t.Fatalf("after the send: %+v", cur)
	}
	if cur.Dispatched != 3 || cur.ReachAtSend == nil || *cur.ReachAtSend != *reach {
		t.Errorf("dispatched %d, reach %+v; want 3 and the first page's reach", cur.Dispatched, cur.ReachAtSend)
	}

	first, err := repo.ReserveTestSends(ctx, "b1", 2)
	if err != nil || first != 1 {
		t.Fatalf("first test sends = %d, %v", first, err)
	}
	if first, _ = repo.ReserveTestSends(ctx, "b1", 3); first != 3 {
		t.Errorf("next test sends start at %d, want 3", first)
	}
}

func pass(context.Context, *models.EmailBroadcast) error { return nil }

func noJobs(context.Context, *sql.Tx) error { return nil }

func TestEmailBroadcastStop(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	repo := repository.NewEmailBroadcastRepository(db)
	if err := repo.Create(ctx, draft("b1")); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Stop(ctx, "b1", "", time.Now()); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("stopping a draft: %v", err)
	}
	if _, err := repo.Schedule(ctx, "b1", "r", "", time.Now(), pass, noJobs); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ClaimPage(ctx, "b1", "r", time.Now(), nil); err != nil || !ok {
		t.Fatalf("claim = %v, %v", ok, err)
	}
	got, err := repo.Stop(ctx, "b1", "op", time.Now())
	if err != nil || got.Status != models.BroadcastStopped || got.FinishedAt == nil {
		t.Fatalf("stop = %+v, %v", got, err)
	}
	// The last page finishing after a stop doesn't turn it to sent, and a
	// later page can't claim.
	if err := repo.FinishSending(ctx, "b1", "r", time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, _ := repo.ClaimPage(ctx, "b1", "r", time.Now(), nil); ok {
		t.Error("a page claimed a stopped broadcast")
	}
	if cur, _ := repo.Get(ctx, "b1"); cur.Status != models.BroadcastStopped {
		t.Errorf("status after a late finish = %s", cur.Status)
	}
}

// TestEmailBroadcastStopAfterLastPage stops a broadcast whose pages are all
// out while its emails are still queued, and refuses once every email has
// settled.
func TestEmailBroadcastStopAfterLastPage(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	repo := repository.NewEmailBroadcastRepository(db)
	for _, id := range []string{"b1", "b2"} {
		if err := repo.Create(ctx, draft(id)); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.Schedule(ctx, id, "r-"+id, "", time.Now(), pass, noJobs); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.ClaimPage(ctx, id, "r-"+id, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := repo.RecordPage(ctx, id, "r-"+id, "", []string{"c1", "c2"}); err != nil {
			t.Fatal(err)
		}
		if err := repo.FinishSending(ctx, id, "r-"+id, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	// b1 has one of its two emails logged; b2 both.
	exec(t, db, `INSERT INTO email_logs (id, template_id, kind, to_email, status, broadcast_id) VALUES
		('l1', 'broadcast', 'marketing', 'a@x.test', 'sent', 'b1'),
		('l2', 'broadcast', 'marketing', 'a@x.test', 'sent', 'b2'),
		('l3', 'broadcast', 'marketing', 'b@x.test', 'skipped_topic_off', 'b2')`)
	got, err := repo.Stop(ctx, "b1", "op", time.Now())
	if err != nil || got.Status != models.BroadcastStopped {
		t.Fatalf("stopping a sent broadcast with an email queued = %+v, %v", got, err)
	}
	if _, err := repo.Stop(ctx, "b2", "op", time.Now()); !errors.Is(err, repository.ErrBroadcastState) {
		t.Errorf("stopping a broadcast whose emails all went: %v", err)
	}
}

func TestBroadcastReachAndPaging(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	seedAudience(t, db)
	exec(t, db, `INSERT INTO email_audiences (id, name, kind, rules) VALUES ('everyone', 'Everyone', 'segment', '{"match":"all","conditions":[]}')`)
	contacts := repository.NewEmailContactRepository(db)

	// c-ann: product updates by default; c-bob and c-cat suppressed; c-imp
	// confirmed import; c-pen pending.
	reach, err := contacts.BroadcastReach(ctx, "everyone", models.TopicProductUpdates)
	if err != nil {
		t.Fatal(err)
	}
	if want := (repository.BroadcastReach{Total: 5, Reachable: 2, Suppressed: 2, Unconfirmed: 1}); reach != want {
		t.Errorf("product updates reach = %+v, want %+v", reach, want)
	}
	// Offers are off unless chosen: only c-imp chose them.
	reach, err = contacts.BroadcastReach(ctx, "everyone", models.TopicOffersEvents)
	if err != nil {
		t.Fatal(err)
	}
	if want := (repository.BroadcastReach{Total: 5, Reachable: 1, Suppressed: 2, Unconfirmed: 1, TopicOff: 1}); reach != want {
		t.Errorf("offers reach = %+v, want %+v", reach, want)
	}

	// No audience, or a deleted one, reaches nobody and leaves nobody out.
	for _, id := range []string{"", "gone"} {
		if reach, err := contacts.BroadcastReach(ctx, id, models.TopicProductUpdates); err != nil || reach != (repository.BroadcastReach{}) {
			t.Errorf("reach of audience %q = %+v, %v; want none", id, reach, err)
		}
	}

	var pages [][]string
	after := ""
	for {
		ids, err := contacts.ReachableIDs(ctx, "everyone", models.TopicProductUpdates, after, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) == 0 {
			break
		}
		pages = append(pages, ids)
		after = ids[len(ids)-1]
	}
	if got := slices.Concat(pages...); !slices.Equal(got, []string{"c-ann", "c-imp"}) {
		t.Errorf("paged = %v, want c-ann then c-imp", got)
	}
	if ids, err := contacts.ReachableIDs(ctx, "gone", models.TopicProductUpdates, "", 10); err != nil || len(ids) != 0 {
		t.Errorf("a deleted audience reaches %v, %v", ids, err)
	}
	exec(t, db, `UPDATE email_topics SET archived_at = now() WHERE key = 'product_updates'`)
	if ids, err := contacts.ReachableIDs(ctx, "everyone", models.TopicProductUpdates, "", 10); err != nil || len(ids) != 0 {
		t.Errorf("an archived topic reaches %v, %v", ids, err)
	}
}

func TestBroadcastReportAndSentLog(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	seedAudience(t, db)
	broadcasts := repository.NewEmailBroadcastRepository(db)
	report := repository.NewEmailBroadcastReportRepository(db)
	start := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)

	prev := draft("b-prev")
	if err := broadcasts.Create(ctx, prev); err != nil {
		t.Fatal(err)
	}
	if err := broadcasts.Create(ctx, draft("b1")); err != nil {
		t.Fatal(err)
	}
	exec(t, db, `UPDATE email_broadcasts SET status = 'sent', started_at = ?0 WHERE id = 'b1'`, start)
	exec(t, db, `UPDATE email_broadcasts SET status = 'sent', started_at = ?0 WHERE id = 'b-prev'`, start.Add(-30*24*time.Hour))

	// c-ann clicked and then turned the topic off from this email; c-imp
	// was delivered; bounce@ bounced; c-cat was suppressed; a test send
	// (no broadcast) opened and must not count.
	exec(t, db, `INSERT INTO email_logs (id, template_id, kind, to_email, status, contact_id, topic, broadcast_id, provider_message_id, delivered_at, first_opened_at, clicks_count, created_at) VALUES
		('l-ann', 'broadcast', 'marketing', 'ann@x.test', 'clicked', 'c-ann', 'product_updates', 'b1', 'p1', ?0::timestamptz + interval '5 minutes', ?0::timestamptz + interval '3 hours', 2, ?0),
		('l-imp', 'broadcast', 'marketing', 'imp@x.test', 'delivered', 'c-imp', 'product_updates', 'b1', 'p2', ?0::timestamptz + interval '5 minutes', NULL, 0, ?0::timestamptz + interval '1 second'),
		('l-bnc', 'broadcast', 'marketing', 'bounce@x.test', 'bounced', NULL, 'product_updates', 'b1', 'p3', NULL, NULL, 0, ?0::timestamptz + interval '2 seconds'),
		('l-cat', 'broadcast', 'marketing', 'cat@x.test', 'skipped_suppressed', 'c-cat', 'product_updates', 'b1', NULL, NULL, NULL, 0, ?0::timestamptz + interval '3 seconds'),
		('l-stp', 'broadcast', 'marketing', 'pen@x.test', 'skipped_stopped', 'c-pen', 'product_updates', 'b1', NULL, NULL, NULL, 0, ?0::timestamptz + interval '4 seconds'),
		('l-test', 'broadcast', 'transactional', 'op@ogen.test', 'opened', NULL, NULL, NULL, 'p4', now(), now(), 0, now()),
		('l-prev', 'broadcast', 'marketing', 'ann@x.test', 'delivered', 'c-ann', 'product_updates', 'b-prev', 'p5', now(), NULL, 0, ?0::timestamptz - interval '30 days')`, start)
	exec(t, db, `INSERT INTO email_events (id, email_log_id, type, occurred_at, svix_id, metadata) VALUES
		('e1', 'l-ann', 'clicked', ?0::timestamptz + interval '3 hours', 's1', '{"link":"https://getogen.com/sets"}'),
		('e2', 'l-ann', 'clicked', ?0::timestamptz + interval '4 hours', 's2', '{"link":"https://getogen.com/sets"}'),
		('e3', 'l-bnc', 'bounced', ?0::timestamptz + interval '1 minute', 's3', NULL)`, start)
	exec(t, db, `UPDATE email_contacts SET topics = topics || '{"product_updates":{"on":false,"source":"link","email_log_id":"l-ann"}}' WHERE id = 'c-ann'`)
	exec(t, db, `INSERT INTO email_bodies (email_log_id, subject, html, text) VALUES ('l-ann', 'Rendered subject', '<p>x</p>', 'x')`)

	f, err := report.Funnel(ctx, "b1")
	if err != nil {
		t.Fatal(err)
	}
	want := repository.BroadcastFunnel{Sent: 3, Delivered: 2, Opened: 1, Clicked: 1, Unsubscribed: 1, Bounced: 1, Suppressed: 1, Stopped: 1}
	if f != want {
		t.Errorf("funnel = %+v\nwant     %+v", f, want)
	}

	totals, err := broadcasts.Totals(ctx, []string{"b1", "b-prev"})
	if err != nil {
		t.Fatal(err)
	}
	if got := totals["b1"]; got.Sent != 3 || got.Delivered != 2 || got.Opened != 1 || got.Clicked != 1 || got.NotSent != 2 {
		t.Errorf("totals = %+v", got)
	}

	opens, err := report.FirstOpens(ctx, "b1", start, 2*time.Hour, 24)
	if err != nil {
		t.Fatal(err)
	}
	if len(opens) != 24 || opens[1] != 1 || sum(opens) != 1 {
		t.Errorf("opens = %v, want one in the 2–4 h bucket", opens)
	}

	links, err := report.Links(ctx, "b1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].URL != "https://getogen.com/sets" || links[0].Clicks != 1 {
		t.Errorf("links = %+v, want one link clicked by one email", links)
	}

	tiers, err := report.Tiers(ctx, "b1")
	if err != nil {
		t.Fatal(err)
	}
	byTier := map[string]repository.TierFunnel{}
	for _, tf := range tiers {
		byTier[tf.TierID] = tf
	}
	if g := byTier["t-gold"]; g.Sent != 1 || g.Clicked != 1 || g.Unsubscribed != 1 || g.TierName == "" {
		t.Errorf("gold tier = %+v", g)
	}
	if none := byTier[""]; none.Sent != 2 {
		t.Errorf("no-workspace row = %+v, want the import and the bounce", none)
	}

	b1, _ := broadcasts.Get(ctx, "b1")
	p, err := report.Previous(ctx, b1)
	if err != nil || p.ID != "b-prev" {
		t.Fatalf("previous = %+v, %v", p, err)
	}
	if _, err := report.Previous(ctx, p); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("the first broadcast has a previous one: %v", err)
	}

	rows, err := report.SentEmails(ctx, repository.SentEmailFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"l-stp", "l-cat", "l-bnc", "l-imp", "l-ann", "l-prev"}) {
		t.Errorf("sent log = %v (newest first, no test send)", ids)
	}
	for _, r := range rows {
		switch r.ID {
		case "l-ann":
			if r.Subject != "Rendered subject" || r.WorkspaceName != "Pro Co" || r.ContactName != "Ann" || r.BroadcastName == "" {
				t.Errorf("ann's row = %+v", r)
			}
		case "l-imp":
			if r.WorkspaceName != "" || r.Subject != "News" {
				t.Errorf("an import with no workspace = %+v", r)
			}
		}
	}
	page, err := report.SentEmails(ctx, repository.SentEmailFilter{BroadcastID: "b1", Statuses: []models.EmailLogStatus{models.EmailLogClicked}, Limit: 10})
	if err != nil || len(page) != 1 || page[0].ID != "l-ann" {
		t.Errorf("filtered sent log = %+v, %v", page, err)
	}
	if _, err := report.SentEmail(ctx, "l-test"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("a test send is in the sent log: %v", err)
	}
}

func TestEmailLibrary(t *testing.T) {
	ctx := t.Context()
	db := openMigratedDB(t)
	lib := repository.NewEmailLibraryRepository(db)
	broadcasts := repository.NewEmailBroadcastRepository(db)

	sb := &models.EmailSavedBlock{ID: "sb1", Name: "Sign-off", Blocks: json.RawMessage(`[{"id":"x","type":"paragraph","content":[]}]`)}
	if err := lib.CreateSavedBlock(ctx, sb); err != nil {
		t.Fatal(err)
	}
	b := draft("b1")
	b.Content = json.RawMessage(`[{"id":"a","type":"paragraph","props":{"savedFrom":"sb1"},"content":[]},{"id":"b","type":"button","props":{"savedFrom":"sb1","label":"x","href":"https://x.test"}}]`)
	if err := broadcasts.Create(ctx, b); err != nil {
		t.Fatal(err)
	}
	use, err := broadcasts.SavedBlockUse(ctx)
	if err != nil || use["sb1"] != 1 {
		t.Errorf("use = %v, %v; want sb1 in one broadcast", use, err)
	}
	sb.Name = "Standard sign-off"
	if err := lib.UpdateSavedBlock(ctx, sb); err != nil {
		t.Fatal(err)
	}
	if err := lib.DeleteSavedBlock(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("deleting an unknown block: %v", err)
	}

	im := &models.EmailImage{ID: "i1", SHA256: "abc", StorageKey: "email/abc.png", URL: "https://img.test/email/abc.png", Width: 10, Height: 10, Bytes: 5, ContentType: "image/png"}
	if err := lib.CreateImage(ctx, im); err != nil {
		t.Fatal(err)
	}
	twin := &models.EmailImage{ID: "i2", SHA256: "abc", StorageKey: "k", URL: "u", ContentType: "image/png"}
	if err := lib.CreateImage(ctx, twin); err != nil || twin.ID != "i1" {
		t.Errorf("the same bytes again = %+v, %v; want the first image", twin, err)
	}
	list, err := lib.ListImages(ctx, 10, time.Time{}, "")
	if err != nil || len(list) != 1 {
		t.Errorf("images = %v, %v", list, err)
	}
}

func exec(t *testing.T, db *bun.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}
