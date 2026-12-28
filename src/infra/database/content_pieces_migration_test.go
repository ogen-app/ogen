package database

import (
	"testing"
)

const (
	contentPiecesUp           = "migrations/20261228120001_content_pieces.up.sql"
	contentPiecesDown         = "migrations/20261228120001_content_pieces.down.sql"
	contentPiecesBackfillUp   = "migrations/20261228120002_content_pieces_backfill.up.sql"
	contentPiecesBackfillDown = "migrations/20261228120002_content_pieces_backfill.down.sql"
)

// TestContentPiecesBackfill checks that the backfill turns same-campaign clone
// chains into sets rooted at the chain's first post, and that a rerun changes
// nothing.
func TestContentPiecesBackfill(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "content_pieces")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	// Step down in reverse order: the same-campaign trigger reads piece_id.
	q.execFile(pieceSameCampaignDown)
	q.execFile(contentPiecesBackfillDown)
	q.execFile(contentPiecesDown)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns_types (id, name, is_system, tenant_id) VALUES ('launch', 'launch', FALSE, 'default')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES
		('c1', 'One', 'launch', 'u', 'default'), ('c2', 'Two', 'launch', 'u', 'default')`)
	q.exec(`INSERT INTO ideas (id, tenant_id, title, created_by_name) VALUES
		('i1', 'default', 'First', 'Owner'), ('i2', 'default', 'Second', 'Owner')`)

	// post inserts a post into campaign, cloned from source ("" for none).
	post := func(id, campaign, source string) {
		t.Helper()
		var src any
		if source != "" {
			src = source
		}
		q.exec(`INSERT INTO posts (id, campaign_id, title, created_by, tenant_id, cloned_from_post_id) VALUES ($1, $2, $1, 'u', 'default', $3)`,
			id, campaign, src)
	}
	// A straight chain A → B → C.
	post("a", "c1", "")
	post("b", "c1", "a")
	post("c", "c1", "b")
	// A branching tree T → U, T → V, U → W.
	post("t", "c1", "")
	post("u", "c1", "t")
	post("v", "c1", "t")
	post("w", "c1", "u")
	// X in c1 → Y in c2 → Z in c2: the cross-campaign link is no edge.
	post("x", "c1", "")
	post("y", "c2", "x")
	post("z", "c2", "y")
	// O's source was deleted; O's clone still makes a set rooted at O.
	post("o", "c1", "gone")
	post("p", "c1", "o")
	// A post nobody cloned, and a same-network copy (no platform or account
	// on either) that stays in its set.
	post("s", "c1", "")
	post("m", "c1", "")
	post("n", "c1", "m")
	// The original's first idea, by position, is the set's.
	q.exec(`INSERT INTO post_ideas (post_id, idea_id, tenant_id, position) VALUES
		('a', 'i2', 'default', 1), ('a', 'i1', 'default', 0)`)

	q.execFile(contentPiecesUp)
	q.execFile(contentPiecesBackfillUp)

	pieceOf := func(postID string) string {
		t.Helper()
		return q.scanString(`SELECT COALESCE(piece_id, '') FROM posts WHERE id = $1`, postID)
	}
	wantSets := []struct {
		original, campaign, idea string
		members                  []string
	}{
		{"a", "c1", "i1", []string{"a", "b", "c"}},
		{"t", "c1", "", []string{"t", "u", "v", "w"}},
		{"y", "c2", "", []string{"y", "z"}},
		{"o", "c1", "", []string{"o", "p"}},
		{"m", "c1", "", []string{"m", "n"}},
	}
	check := func(t *testing.T) {
		t.Helper()
		if n := q.scanInt(`SELECT count(*) FROM content_pieces`); n != len(wantSets) {
			t.Fatalf("content_pieces has %d rows, want %d", n, len(wantSets))
		}
		for _, want := range wantSets {
			id := q.scanString(`SELECT 'pc' || substr(md5('content_piece:' || $1::text), 1, 14)`, want.original)
			row := q.scanString(`SELECT original_post_id || '|' || campaign_id || '|' || tenant_id || '|' || COALESCE(idea_id, '') FROM content_pieces WHERE id = $1`, id)
			if wantRow := want.original + "|" + want.campaign + "|default|" + want.idea; row != wantRow {
				t.Errorf("set of %s = %q, want %q", want.original, row, wantRow)
			}
			for _, member := range want.members {
				if got := pieceOf(member); got != id {
					t.Errorf("post %s is in set %q, want %q (rooted at %s)", member, got, id, want.original)
				}
			}
			if n := q.scanInt(`SELECT count(*) FROM posts WHERE piece_id = $1`, id); n != len(want.members) {
				t.Errorf("set of %s has %d posts, want %d", want.original, n, len(want.members))
			}
		}
		for _, alone := range []string{"x", "s"} {
			if got := pieceOf(alone); got != "" {
				t.Errorf("post %s is in set %q, want none", alone, got)
			}
		}
		if n := q.scanInt(`SELECT count(*) FROM posts WHERE adapted_from_version_id IS NOT NULL`); n != 0 {
			t.Errorf("%d backfilled posts track a version, want none", n)
		}
	}
	check(t)

	// A rerun changes nothing.
	q.execFile(contentPiecesBackfillUp)
	check(t)
}
