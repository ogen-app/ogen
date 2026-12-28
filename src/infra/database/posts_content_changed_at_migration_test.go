package database

import (
	"testing"
	"time"
)

const (
	contentChangedUp   = "migrations/20261228160001_posts_content_changed_at.up.sql"
	contentChangedDown = "migrations/20261228160001_posts_content_changed_at.down.sql"
)

// TestPostsContentChangedAt checks the backfill and that only a change of the
// body moves the stamp.
func TestPostsContentChangedAt(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "content_changed_at")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES ('c1', 'One', 'launch', 'u', 'default')`)

	q.execFile(contentChangedDown)
	q.exec(`INSERT INTO posts (id, campaign_id, title, content, created_by, tenant_id, updated_at)
		VALUES ('p', 'c1', 't', 'Body', 'u', 'default', '2026-02-01T00:00:00Z')`)
	q.execFile(contentChangedUp)

	changedAt := func() time.Time {
		t.Helper()
		var at time.Time
		if err := db.DB.QueryRowContext(ctx, `SELECT content_changed_at FROM posts WHERE id = 'p'`).Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if got := changedAt(); !got.Equal(time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("backfilled content_changed_at = %v, want updated_at", got)
	}

	before := changedAt()
	q.exec(`UPDATE posts SET title = 'New title', scheduled_at = now() WHERE id = 'p'`)
	q.exec(`UPDATE posts SET content = 'Body' WHERE id = 'p'`)
	if got := changedAt(); !got.Equal(before) {
		t.Fatalf("a title, date or same-text save moved content_changed_at to %v", got)
	}
	q.exec(`UPDATE posts SET content = 'New body' WHERE id = 'p'`)
	if got := changedAt(); !got.After(before) {
		t.Fatalf("a body change left content_changed_at at %v", got)
	}
}
