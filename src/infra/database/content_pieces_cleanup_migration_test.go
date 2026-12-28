package database

import (
	"strings"
	"testing"
)

const (
	contentPiecesCleanupUp = "migrations/20261228140001_content_pieces_cleanup.up.sql"
	pieceSameCampaignUp    = "migrations/20261228140002_posts_piece_same_campaign.up.sql"
	pieceSameCampaignDown  = "migrations/20261228140002_posts_piece_same_campaign.down.sql"
)

// TestContentPiecesCleanup checks that the cleanup mends the sets left before
// posts left their set on a move or a delete, that a rerun changes nothing,
// and that the trigger then refuses a move of a post still in a set.
func TestContentPiecesCleanup(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "content_pieces_cleanup")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)
	// The broken rows below are what the trigger now forbids.
	q.execFile(pieceSameCampaignDown)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES
		('c1', 'One', 'launch', 'u', 'default'), ('c2', 'Two', 'launch', 'u', 'default')`)
	q.exec(`INSERT INTO ideas (id, tenant_id, title, created_by_name) VALUES ('idea-b', 'default', 'B', 'Owner')`)

	post := func(id, campaign, scheduled string) {
		t.Helper()
		var at any
		if scheduled != "" {
			at = scheduled
		}
		q.exec(`INSERT INTO posts (id, campaign_id, title, created_by, tenant_id, scheduled_at) VALUES ($1, $2, $1, 'u', 'default', $3)`, id, campaign, at)
		q.exec(`INSERT INTO post_versions (id, tenant_id, post_id, version_number, content, note, creator) VALUES ($1, 'default', $2, 1, '', '', 'user')`, "v-"+id, id)
	}
	set := func(piece, campaign, original string, members ...string) {
		t.Helper()
		q.exec(`INSERT INTO content_pieces (id, tenant_id, campaign_id, original_post_id) VALUES ($1, 'default', $2, $3)`, piece, campaign, original)
		for _, m := range members {
			q.exec(`UPDATE posts SET piece_id = $1, adapted_from_version_id = $2 WHERE id = $3`, piece, "v-"+original, m)
		}
	}
	// s1: one member moved to c2.
	post("o1", "c1", "")
	post("m1", "c1", "")
	post("moved1", "c2", "")
	set("s1", "c1", "o1", "o1", "m1", "moved1")
	// s2: its original moved to c2; b, dated first, takes over.
	post("o2", "c1", "")
	post("a", "c1", "2026-12-12T09:00:00Z")
	post("b", "c1", "2026-12-10T09:00:00Z")
	set("s2", "c1", "o2", "o2", "a", "b")
	q.exec(`UPDATE posts SET campaign_id = 'c2' WHERE id = 'o2'`)
	q.exec(`INSERT INTO post_ideas (post_id, idea_id, tenant_id) VALUES ('b', 'idea-b', 'default')`)
	// s3: its other member was deleted, leaving one.
	post("o3", "c1", "")
	post("m3", "c1", "")
	set("s3", "c1", "o3", "o3", "m3")
	q.exec(`DELETE FROM posts WHERE id = 'm3'`)

	q.execFile(contentPiecesCleanupUp)

	state := func() string {
		t.Helper()
		return q.scanString(`SELECT string_agg(id || '=' || COALESCE(piece_id, '-') || '/' || COALESCE(adapted_from_version_id, '-'), ' ' ORDER BY id) FROM posts`) +
			" | " + q.scanString(`SELECT COALESCE(string_agg(id || ':' || original_post_id || ':' || COALESCE(idea_id, '-'), ' ' ORDER BY id), '') FROM content_pieces`)
	}
	want := "a=s2/- b=s2/- m1=s1/v-o1 moved1=-/- o1=s1/v-o1 o2=-/- o3=-/- | s1:o1:- s2:b:idea-b"
	if got := state(); got != want {
		t.Fatalf("after the cleanup:\n got %s\nwant %s", got, want)
	}

	q.execFile(contentPiecesCleanupUp)
	if got := state(); got != want {
		t.Fatalf("a rerun changed:\n got %s\nwant %s", got, want)
	}

	q.execFile(pieceSameCampaignUp)
	_, err := db.DB.ExecContext(ctx, `UPDATE posts SET campaign_id = 'c2' WHERE id = 'm1'`)
	if err == nil || !strings.Contains(err.Error(), "posts_piece_same_campaign") && !strings.Contains(err.Error(), "can't move to another campaign") {
		t.Fatalf("moving a post in a set = %v, want the trigger's refusal", err)
	}
	// A post in no set moves freely.
	q.exec(`UPDATE posts SET campaign_id = 'c2' WHERE id = 'o3'`)
}
