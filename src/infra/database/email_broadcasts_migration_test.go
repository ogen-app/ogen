package database

import "testing"

// TestEmailBroadcastsMigration checks a broadcast's emails can't name a
// status it doesn't have, that a deleted audience leaves its broadcasts in
// place, and that the down migration takes the tables and the log column
// away and the up migration puts them back.
func TestEmailBroadcastsMigration(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "email_broadcasts")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	q.exec(`INSERT INTO email_audiences (id, name, kind) VALUES ('l1', 'List', 'list')`)
	q.exec(`INSERT INTO email_broadcasts (id, name, topic, audience_id) VALUES ('b1', 'News', 'product_updates', 'l1')`)
	if _, err := db.DB.ExecContext(ctx, `INSERT INTO email_broadcasts (id, name, status) VALUES ('b2', 'X', 'queued')`); err == nil {
		t.Fatal("a broadcast with an unknown status was accepted")
	}
	q.exec(`INSERT INTO email_logs (id, template_id, kind, to_email, status, broadcast_id) VALUES ('l', 'broadcast', 'marketing', 'a@x.test', 'sent', 'b1')`)
	q.exec(`DELETE FROM email_audiences WHERE id = 'l1'`)
	if got := q.scanString(`SELECT status || '|' || (audience_id IS NULL)::text FROM email_broadcasts WHERE id = 'b1'`); got != "draft|true" {
		t.Fatalf("after the audience went, the broadcast = %q", got)
	}

	q.execFile(emailBroadcastsDown)
	if n := q.scanInt(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'email_logs' AND column_name = 'broadcast_id'`); n != 0 {
		t.Fatal("down left email_logs.broadcast_id")
	}
	q.execFile(emailBroadcastsUp)
	q.exec(`INSERT INTO email_saved_blocks (id, name, blocks) VALUES ('s', 'Sign-off', '[]')`)
}
