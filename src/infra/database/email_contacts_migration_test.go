package database

import "testing"

const (
	emailContactsUp     = "migrations/20261230100001_email_contacts.up.sql"
	emailContactsDown   = "migrations/20261230100001_email_contacts.down.sql"
	emailAudiencesUp    = "migrations/20261230100002_email_audiences.up.sql"
	emailAudiencesDown  = "migrations/20261230100002_email_audiences.down.sql"
	emailBroadcastsUp   = "migrations/20261231100663_email_broadcasts.up.sql"
	emailBroadcastsDown = "migrations/20261231100663_email_broadcasts.down.sql"
)

// TestEmailContactsBackfillAndTrigger checks every account becomes a contact
// with no choices, and that the trigger keeps contacts in step with accounts:
// new accounts, taking over an import, renames, and an email change that
// merges into an import.
func TestEmailContactsBackfillAndTrigger(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "email_contacts")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	// Step down in reverse order: broadcasts depend on audiences, which
	// depend on contacts.
	q.execFile(emailBroadcastsDown)
	q.execFile(emailAudiencesDown)
	q.execFile(emailContactsDown)
	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('old', ' Old@X.test ', 'x', 'Old')`)
	q.execFile(emailContactsUp)
	q.execFile(emailAudiencesUp)
	q.execFile(emailBroadcastsUp)

	if got := q.scanString(`SELECT email || '|' || source || '|' || topics::text || '|' || (confirmed_at IS NOT NULL)::text FROM email_contacts WHERE account_id = 'old'`); got != "old@x.test|account|{}|true" {
		t.Fatalf("backfilled contact = %q", got)
	}
	if n := q.scanInt(`SELECT count(*) FROM email_topics WHERE archived_at IS NULL AND subscribe_new`); n != 2 {
		t.Fatalf("default-on seeded topics = %d, want 2", n)
	}

	// A new account gets a contact.
	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a1', 'Ann@X.test', 'x', 'Ann')`)
	if got := q.scanString(`SELECT email FROM email_contacts WHERE account_id = 'a1'`); got != "ann@x.test" {
		t.Fatalf("new account contact email = %q", got)
	}

	// An account at an imported address takes the import over, keeping its
	// choices and consent and confirming it.
	q.exec(`INSERT INTO email_contacts (id, email, name, source, consent, topics) VALUES
		('imp1', 'bob@x.test', 'Bobby', 'import', '{"method":"event"}', '{"offers_events":{"on":true,"source":"import"}}')`)
	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('b1', 'bob@x.test', 'x', 'Bob')`)
	if got := q.scanString(`SELECT id || '|' || source || '|' || name || '|' || (topics->'offers_events'->>'on') || '|' || (confirmed_at IS NOT NULL)::text FROM email_contacts WHERE account_id = 'b1'`); got != "imp1|account|Bob|true|true" {
		t.Fatalf("taken-over import = %q", got)
	}

	// A rename follows; an email change moves the contact.
	q.exec(`UPDATE accounts SET name = 'Ann B' WHERE id = 'a1'`)
	q.exec(`UPDATE accounts SET email = 'ann@new.test' WHERE id = 'a1'`)
	if got := q.scanString(`SELECT email || '|' || name FROM email_contacts WHERE account_id = 'a1'`); got != "ann@new.test|Ann B" {
		t.Fatalf("after rename and email change = %q", got)
	}

	// An email change onto an import's address merges: the account's contact
	// keeps its id, the stricter choices and the import's consent and logs.
	q.exec(`UPDATE email_contacts SET topics = '{"product_updates":{"on":true,"source":"user"},"tips_onboarding":{"on":true,"source":"user"}}' WHERE account_id = 'a1'`)
	q.exec(`INSERT INTO email_contacts (id, email, source, consent, confirmed_at, topics) VALUES
		('imp2', 'ann@work.test', 'import', '{"method":"form"}', now(),
		 '{"product_updates":{"on":false,"source":"link"},"offers_events":{"on":true,"source":"import"}}')`)
	q.exec(`INSERT INTO email_logs (id, template_id, kind, to_email, status, contact_id) VALUES ('l1', 'x', 'marketing', 'ann@work.test', 'sent', 'imp2')`)
	ownID := q.scanString(`SELECT id FROM email_contacts WHERE account_id = 'a1'`)
	q.exec(`UPDATE accounts SET email = 'Ann@Work.test' WHERE id = 'a1'`)

	if n := q.scanInt(`SELECT count(*) FROM email_contacts WHERE id = 'imp2'`); n != 0 {
		t.Fatal("the merged import still exists")
	}
	got := q.scanString(`SELECT id || '|' || email || '|' || (topics->'product_updates'->>'on') || '|' || (topics->'tips_onboarding'->>'on') || '|' ||
		(topics->'offers_events'->>'on') || '|' || (consent->>'method') FROM email_contacts WHERE account_id = 'a1'`)
	if want := ownID + "|ann@work.test|false|true|true|form"; got != want {
		t.Fatalf("merged contact = %q, want %q", got, want)
	}
	if got := q.scanString(`SELECT contact_id FROM email_logs WHERE id = 'l1'`); got != ownID {
		t.Fatalf("log moved to %q", got)
	}

	// Another account's contact is never taken.
	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('c1', 'BOB@x.test', 'x', 'Case twin')`)
	if n := q.scanInt(`SELECT count(*) FROM email_contacts WHERE account_id = 'c1'`); n != 0 {
		t.Fatal("a case twin of another account's address got a contact")
	}
	if got := q.scanString(`SELECT account_id FROM email_contacts WHERE email = 'bob@x.test'`); got != "b1" {
		t.Fatalf("bob's contact now belongs to %q", got)
	}
}
