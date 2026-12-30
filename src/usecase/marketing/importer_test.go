package marketing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/pgtest"
)

type recordedConfirms struct{ ids []string }

func (r *recordedConfirms) EnqueueContactConfirmTx(_ context.Context, _ *sql.Tx, contactID, _, _ string) error {
	r.ids = append(r.ids, contactID)
	return nil
}

// importCSV is 87 data rows: 80 new addresses, 3 existing contacts, 2
// suppressed new addresses, a row with no address and a repeat.
func importCSV() []byte {
	var b strings.Builder
	b.WriteString("\xef\xbb\xbfName,Email address,Company\n")
	for i := range 80 {
		fmt.Fprintf(&b, "Person %d,person%d@new.test,Co\n", i, i)
	}
	b.WriteString("Ann,ANN@x.test,Co\nBob,bob@x.test,Co\nImp,imp@x.test,Co\n")
	b.WriteString("Gone,gone@x.test,Co\nSpam,spam@x.test,Co\n")
	b.WriteString("Nobody,,Co\n")
	b.WriteString("Again,person1@new.test,Co\n")
	return []byte(b.String())
}

func TestImport(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a-ann', 'ann@x.test', 'x', 'Ann'), ('a-bob', 'bob@x.test', 'x', 'Bob')`,
		`UPDATE email_contacts SET topics = '{"offers_events":{"on":false,"source":"user"}}' WHERE account_id = 'a-ann'`,
		`INSERT INTO email_contacts (id, email, name, source, confirmed_at) VALUES ('c-imp', 'imp@x.test', 'Imp', 'import', now())`,
		`INSERT INTO email_suppressions (id, email, scope, reason, source) VALUES ('s1', 'gone@x.test', 'all', 'bounce', 'webhook'), ('s2', 'spam@x.test', 'marketing', 'unsubscribe', 'user')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	contacts := repository.NewEmailContactRepository(db)
	audiences := repository.NewEmailAudienceRepository(db)
	confirms := &recordedConfirms{}
	im := NewImporter(db, repository.NewEmailTopicRepository(db), contacts, repository.NewEmailSuppressionRepository(db), audiences, confirms)

	prep, err := im.Prepare(importCSV())
	if err != nil || prep.RowCount != 87 || len(prep.Sample) != 5 || prep.Headers[0] != "Name" || prep.Suggested != (Mapping{Email: 1, Name: 0}) {
		t.Fatalf("prepare = %+v, %v", prep, err)
	}
	review, err := im.Review(ctx, importCSV(), prep.Suggested)
	if err != nil {
		t.Fatal(err)
	}
	if review.New != 80 || review.Existing != 3 || review.Suppressed != 2 || review.Invalid != 2 || len(review.Problems) != 2 {
		t.Fatalf("review = %+v", review)
	}
	if review.Problems[0] != (Problem{Row: 87, Reason: ProblemMissingEmail}) || review.Problems[1].Reason != ProblemDuplicate {
		t.Fatalf("problems = %+v", review.Problems)
	}

	done, err := im.Commit(ctx, Commit{
		CSV: importCSV(), Mapping: prep.Suggested, ConsentMethod: "event", ConsentStatement: "Signed up at the launch event",
		Topics: []string{models.TopicOffersEvents}, NewListName: "Launch event", Actor: "op@ogen.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if done.Created != 80 || done.Existing != 3 || done.Suppressed != 2 || done.Invalid != 2 || done.ConfirmationsSent != 80 || done.ListID == "" || len(confirms.ids) != 80 {
		t.Fatalf("commit = %+v", done)
	}

	p, err := contacts.GetByEmail(ctx, "person7@new.test")
	if err != nil || p.Confirmed() || p.Source != models.ContactSourceImport || p.Name != "Person 7" || p.Consent == nil || p.Consent.By != "op@ogen.test" || !p.Topics[models.TopicOffersEvents].On {
		t.Fatalf("imported contact = %+v, %v", p, err)
	}
	// An import never turns a topic back on, but fills one never chosen.
	ann, _ := contacts.GetByEmail(ctx, "ann@x.test")
	imp, _ := contacts.GetByEmail(ctx, "imp@x.test")
	if ann.Topics[models.TopicOffersEvents].On || !imp.Topics[models.TopicOffersEvents].On {
		t.Fatalf("existing topics: ann %+v imp %+v", ann.Topics, imp.Topics)
	}
	members, err := contacts.Count(ctx, repository.ContactQuery{AudienceID: done.ListID})
	if err != nil || members.Total != 83 {
		t.Fatalf("list members = %+v, %v", members, err)
	}
	// Pending contacts reach nobody until they confirm: Bob and Imp do, Ann
	// turned Offers off.
	if members.Reach[models.TopicOffersEvents] != 2 {
		t.Fatalf("reach before confirming = %+v", members.Reach)
	}
	if err := contacts.Confirm(ctx, p.ID, p.Email, p.CreatedAt); err != nil {
		t.Fatal(err)
	}
	if after, _ := contacts.Count(ctx, repository.ContactQuery{AudienceID: done.ListID}); after.Reach[models.TopicOffersEvents] != 3 {
		t.Fatalf("reach after one confirms = %+v", after.Reach)
	}

	// A retried commit creates nothing, sends no second confirmation and
	// fills the list it made the first time, found by name.
	again, err := im.Commit(ctx, Commit{
		CSV: importCSV(), Mapping: prep.Suggested, ConsentMethod: "event", ConsentStatement: "Signed up at the launch event",
		Topics: []string{models.TopicOffersEvents}, NewListName: "launch EVENT", Actor: "op@ogen.test",
	})
	if err != nil || again.Created != 0 || again.Existing != 83 || again.ConfirmationsSent != 0 || again.ListID != done.ListID || len(confirms.ids) != 80 {
		t.Fatalf("retried commit = %+v, %v", again, err)
	}
	lists, err := audiences.List(ctx, models.AudienceList)
	if err != nil || len(lists) != 1 {
		t.Fatalf("lists after a retry = %+v, %v", lists, err)
	}

	// Naming the list by id works the same.
	byID, err := im.Commit(ctx, Commit{CSV: importCSV(), Mapping: prep.Suggested, ConsentMethod: "event", ConsentStatement: "x", ListID: done.ListID, SkipConfirmation: true})
	if err != nil || byID.Created != 0 || byID.Existing != 83 || byID.ListID != done.ListID {
		t.Fatalf("commit by list id = %+v, %v", byID, err)
	}
}

// racingContacts makes addr a contact, as a signup would, just before the
// import inserts its new contacts.
type racingContacts struct {
	repository.EmailContactRepository
	db   *bun.DB
	addr string
}

func (r racingContacts) InsertImported(ctx context.Context, db bun.IDB, in []repository.ImportedContact, consent models.EmailConsent, confirmedAt *time.Time, topics map[string]models.TopicChoice) (map[string]string, error) {
	if _, err := r.db.ExecContext(ctx, `INSERT INTO email_contacts (id, email, source) VALUES ('c-late', ?, 'import')`, r.addr); err != nil {
		return nil, err
	}
	return r.EmailContactRepository.InsertImported(ctx, db, in, consent, confirmedAt, topics)
}

func TestImportContactMadeMeanwhile(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	contacts := racingContacts{EmailContactRepository: repository.NewEmailContactRepository(db), db: db, addr: "late@x.test"}
	confirms := &recordedConfirms{}
	im := NewImporter(db, repository.NewEmailTopicRepository(db), contacts, repository.NewEmailSuppressionRepository(db), repository.NewEmailAudienceRepository(db), confirms)

	done, err := im.Commit(ctx, Commit{
		CSV: []byte("email\nearly@x.test\nlate@x.test\n"), Mapping: Mapping{Email: 0, Name: -1}, ConsentMethod: "form", ConsentStatement: "Opted in",
		Topics: []string{models.TopicOffersEvents}, NewListName: "Late", Actor: "op@ogen.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	// The address that became a contact meanwhile counts as existing: no
	// confirmation, but the topic and the list.
	if done.Created != 1 || done.Existing != 1 || done.ConfirmationsSent != 1 || len(confirms.ids) != 1 || confirms.ids[0] == "c-late" {
		t.Fatalf("commit = %+v, confirms %v", done, confirms.ids)
	}
	late, err := contacts.GetByID(ctx, "c-late")
	if err != nil || !late.Topics[models.TopicOffersEvents].On {
		t.Fatalf("late contact = %+v, %v", late, err)
	}
	var inList bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM email_audience_members WHERE audience_id = ? AND contact_id = 'c-late')`, done.ListID).Scan(&inList); err != nil || !inList {
		t.Fatalf("late contact in list = %v, %v", inList, err)
	}
}

func TestImportsIntoOneNewList(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	im := NewImporter(db, repository.NewEmailTopicRepository(db), repository.NewEmailContactRepository(db), repository.NewEmailSuppressionRepository(db), repository.NewEmailAudienceRepository(db), nil)
	in := Commit{
		CSV: []byte("email\na@x.test\nb@x.test\n"), Mapping: Mapping{Email: 0, Name: -1}, ConsentMethod: "form", ConsentStatement: "Opted in",
		NewListName: "Spring fair", SkipConfirmation: true,
	}

	// Overlapping commits naming the same new list fill one list.
	const runs = 4
	var (
		wg   sync.WaitGroup
		done [runs]*Committed
		errs [runs]error
	)
	for i := range runs {
		wg.Go(func() { done[i], errs[i] = im.Commit(ctx, in) })
	}
	wg.Wait()
	created := 0
	for i := range runs {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if done[i].ListID != done[0].ListID {
			t.Fatalf("list ids = %s, %s", done[i].ListID, done[0].ListID)
		}
		created += done[i].Created
	}
	var lists, members int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM email_audiences WHERE name = 'Spring fair'`).Scan(&lists); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM email_audience_members WHERE audience_id = ?`, done[0].ListID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if lists != 1 || members != 2 || created != 2 {
		t.Fatalf("lists = %d, members = %d, created = %d", lists, members, created)
	}
}

func TestImportRefusals(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO email_audiences (id, name, kind, rules) VALUES ('seg', 'Seg', 'segment', '{"conditions":[]}')`); err != nil {
		t.Fatal(err)
	}
	im := NewImporter(db, repository.NewEmailTopicRepository(db), repository.NewEmailContactRepository(db), repository.NewEmailSuppressionRepository(db), repository.NewEmailAudienceRepository(db), nil)
	csv := []byte("email\na@b.test\n")
	ok := Commit{CSV: csv, Mapping: Mapping{Email: 0, Name: -1}, ConsentMethod: "form", ConsentStatement: "Opted in", SkipConfirmation: true}

	cases := []struct {
		name   string
		mutate func(*Commit)
		want   error
	}{
		{"no consent", func(c *Commit) { c.ConsentStatement = " " }, ErrImportConsent},
		{"confirmation without a sender", func(c *Commit) { c.SkipConfirmation = false }, ErrImportConfirm},
		{"unknown topic", func(c *Commit) { c.Topics = []string{"nope"} }, ErrUnknownTopic},
		{"a segment as the list", func(c *Commit) { c.ListID = "seg" }, ErrImportList},
		{"two lists", func(c *Commit) { c.ListID, c.NewListName = "seg", "New" }, ErrImportList},
		{"unknown list", func(c *Commit) { c.ListID = "nope" }, sql.ErrNoRows},
		{"mapping out of range", func(c *Commit) { c.Mapping.Email = 3 }, ErrImportMapping},
		{"not a CSV", func(c *Commit) { c.CSV = []byte("a,\"b\nc") }, ErrImportCSV},
		{"too large", func(c *Commit) { c.CSV = make([]byte, MaxImportBytes+1) }, ErrImportTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := ok
			tc.mutate(&in)
			if _, err := im.Commit(ctx, in); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestValidAddress(t *testing.T) {
	for addr, want := range map[string]bool{
		"a@b.test": true, "first.last+tag@sub.example.co": true,
		"a@localhost": false, "a@b.": false, "Ann <a@b.test>": false, "no-at.test": false, "a b@c.test": false,
	} {
		if got := validAddress(addr); got != want {
			t.Errorf("validAddress(%q) = %v", addr, got)
		}
	}
}
