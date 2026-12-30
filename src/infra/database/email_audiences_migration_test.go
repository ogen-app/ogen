package database

import "testing"

// TestEmailAudiencesMergeKeepsLists checks an account email change that
// merges into an imported contact carries the import's list memberships
// over, and that after the down migration a merge still works without the
// membership table.
func TestEmailAudiencesMergeKeepsLists(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "email_audiences")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a1', 'ann@x.test', 'x', 'Ann')`)
	q.exec(`INSERT INTO email_contacts (id, email, source, confirmed_at) VALUES ('imp', 'ann@work.test', 'import', now())`)
	q.exec(`INSERT INTO email_audiences (id, name, kind) VALUES ('l1', 'Event', 'list'), ('l2', 'Other', 'list')`)
	own := q.scanString(`SELECT id FROM email_contacts WHERE account_id = 'a1'`)
	q.exec(`INSERT INTO email_audience_members (audience_id, contact_id) VALUES ('l1', 'imp'), ('l2', 'imp'), ('l2', $1)`, own)

	q.exec(`UPDATE accounts SET email = 'ann@work.test' WHERE id = 'a1'`)
	if n := q.scanInt(`SELECT count(*) FROM email_audience_members WHERE contact_id = $1`, own); n != 2 {
		t.Fatalf("merged contact is in %d lists, want 2", n)
	}

	// A segment needs rules and can't sync from a group.
	if _, err := db.DB.ExecContext(ctx, `INSERT INTO email_audiences (id, name, kind) VALUES ('s', 'S', 'segment')`); err == nil {
		t.Fatal("a segment without rules was accepted")
	}

	// Broadcasts reference audiences, so they go first.
	q.execFile(emailBroadcastsDown)
	q.execFile(emailAudiencesDown)
	q.exec(`INSERT INTO email_contacts (id, email, source, confirmed_at) VALUES ('imp2', 'ann@home.test', 'import', now())`)
	q.exec(`UPDATE accounts SET email = 'ann@home.test' WHERE id = 'a1'`)
	if got := q.scanString(`SELECT id || '|' || email FROM email_contacts WHERE account_id = 'a1'`); got != own+"|ann@home.test" {
		t.Fatalf("after down, the merge left %q", got)
	}
}
