package database

import (
	"database/sql"
	"testing"
)

const (
	contentChangedByUp   = "migrations/20261230100668_posts_content_changed_by.up.sql"
	contentChangedByDown = "migrations/20261230100668_posts_content_changed_by.down.sql"
)

// TestPostsContentChangedBy checks the backfill, that only a change of the
// body moves the author, and that the down migration leaves the timestamp
// trigger working.
func TestPostsContentChangedBy(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "content_changed_by")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES ('c1', 'One', 'launch', 'u', 'default')`)

	q.execFile(contentChangedByDown)
	q.exec(`INSERT INTO posts (id, campaign_id, title, content, created_by, tenant_id, updated_by)
		VALUES ('p', 'c1', 't', 'Body', 'u', 'default', 'marta'), ('q', 'c1', 't', 'Body', 'u', 'default', NULL)`)
	q.execFile(contentChangedByUp)

	changedBy := func(id string) string {
		t.Helper()
		var by sql.NullString
		if err := db.DB.QueryRowContext(ctx, `SELECT content_changed_by FROM posts WHERE id = $1`, id).Scan(&by); err != nil {
			t.Fatal(err)
		}
		return by.String
	}
	if got, none := changedBy("p"), changedBy("q"); got != "marta" || none != "" {
		t.Fatalf("backfilled content_changed_by = %q, %q; want marta and none", got, none)
	}

	// Another member's title, date or same-text save isn't a change of the text.
	q.exec(`UPDATE posts SET title = 'New title', scheduled_at = now(), updated_by = 'oleh' WHERE id = 'p'`)
	q.exec(`UPDATE posts SET content = 'Body', updated_by = 'oleh' WHERE id = 'p'`)
	if got := changedBy("p"); got != "marta" {
		t.Fatalf("a title, date or same-text save moved content_changed_by to %q", got)
	}
	q.exec(`UPDATE posts SET content = 'New body', updated_by = 'ira' WHERE id = 'p'`)
	if got := changedBy("p"); got != "ira" {
		t.Fatalf("a body change by ira left content_changed_by at %q", got)
	}
	// A job's write leaves updated_by alone, so the last member stays.
	q.exec(`UPDATE posts SET updated_by = 'oleh', title = 'x' WHERE id = 'p'`)
	q.exec(`UPDATE posts SET content = 'Job body' WHERE id = 'p'`)
	if got := changedBy("p"); got != "oleh" {
		t.Fatalf("a job's body change: content_changed_by = %q, want the last member", got)
	}

	q.execFile(contentChangedByDown)
	q.exec(`UPDATE posts SET content = 'After down' WHERE id = 'p'`)
	var has bool
	if err := db.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
		WHERE table_name = 'posts' AND column_name = 'content_changed_by')`).Scan(&has); err != nil {
		t.Fatal(err)
	}
	if has {
		t.Fatal("the down migration left content_changed_by")
	}
}
