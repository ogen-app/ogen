package database

import (
	"testing"
)

// TestTenantPostCounts checks that every delete path counts the workspace's
// deleted posts, and that deleting a workspace leaves no count behind.
func TestTenantPostCounts(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "tenant_post_counts")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO tenants (id, name, slug, tier_id) VALUES ('t2', 'Two', 'two', 'default')`)
	q.exec(`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES
		('c1', 'One', 'launch', 'u', 'default'), ('c2', 'Two', 'launch', 'u', 'default'), ('c3', 'Three', 'launch', 'u', 't2')`)
	q.exec(`INSERT INTO posts (id, campaign_id, title, content, created_by, tenant_id) VALUES
		('p1', 'c1', 't', 'b', 'u', 'default'), ('p2', 'c1', 't', 'b', 'u', 'default'),
		('p3', 'c2', 't', 'b', 'u', 'default'), ('p4', 'c2', 't', 'b', 'u', 'default'),
		('p5', 'c3', 't', 'b', 'u', 't2')`)

	deleted := func(tenant string) int64 {
		t.Helper()
		var n int64
		if err := db.DB.QueryRowContext(ctx, `SELECT COALESCE((SELECT deleted FROM tenant_post_counts WHERE tenant_id = $1), 0)`, tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	q.exec(`DELETE FROM posts WHERE id = 'p1'`)
	if got := deleted("default"); got != 1 {
		t.Fatalf("after one delete, deleted = %d, want 1", got)
	}
	q.exec(`DELETE FROM campaigns WHERE id = 'c2'`)
	if got := deleted("default"); got != 3 {
		t.Fatalf("after a campaign's two posts went with it, deleted = %d, want 3", got)
	}
	if got := deleted("t2"); got != 0 {
		t.Fatalf("another workspace's deleted = %d, want 0", got)
	}

	q.exec(`DELETE FROM campaigns WHERE tenant_id = 't2'`)
	if got := deleted("t2"); got != 1 {
		t.Fatalf("t2's deleted = %d, want 1", got)
	}
	q.exec(`DELETE FROM tenants WHERE id = 't2'`)
	if got := deleted("t2"); got != 0 {
		t.Fatalf("a deleted workspace kept a count of %d", got)
	}
}
