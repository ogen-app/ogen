package database

import (
	"testing"
)

const (
	evergreenSinglePhaseUp   = "migrations/20261211100000_evergreen_single_phase.up.sql"
	evergreenSinglePhaseDown = "migrations/20261211100000_evergreen_single_phase.down.sql"
)

// TestEvergreenSinglePhase steps the migration back to the three seeded
// evergreen phases, puts posts and a phase plan on them, re-applies it and
// checks evergreen is left with one phase that every post sits on.
func TestEvergreenSinglePhase(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "evergreen_phase")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}

	q := newMigrationSQL(t, db)

	phases := func(typeID string) string {
		t.Helper()
		return q.scanString(`SELECT string_agg(id || ':' || name || ':' || sequence, ',' ORDER BY sequence)
			FROM campaigns_types_phases WHERE campaign_type_id = '` + typeID + `'`)
	}

	q.execFile(evergreenSinglePhaseDown)
	if got := phases("uw"); got != "Kj:Foundation:1,hD:Distribute & Cross-Link:2,IO:Refresh & Compound:3" {
		t.Fatalf("evergreen phases after down = %q, want the three seeded ones", got)
	}
	awareness := phases("Uk")

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id, start_date, end_date) VALUES
		('ce', 'Evergreen', 'uw', 'u', 'default', '2026-12-01', '2026-12-31'),
		('ca', 'Awareness', 'Uk', 'u', 'default', '2026-12-01', '2026-12-31')`)
	q.exec(`INSERT INTO posts (id, campaign_id, title, created_by, tenant_id, campaign_type_phase_id) VALUES
		('p1', 'ce', 'one', 'u', 'default', 'Kj'),
		('p2', 'ce', 'two', 'u', 'default', 'hD'),
		('p3', 'ce', 'three', 'u', 'default', 'IO'),
		('p4', 'ce', 'unphased', 'u', 'default', NULL),
		('pa', 'ca', 'awareness', 'u', 'default', 'xh')`)
	q.exec(`INSERT INTO campaign_phase_windows (campaign_id, phase_id, tenant_id, start_date, end_date) VALUES
		('ce', 'Kj', 'default', '2026-12-01', '2026-12-05'), ('ce', 'hD', 'default', '2026-12-06', '2026-12-20'),
		('ce', 'IO', 'default', '2026-12-21', '2026-12-31'),
		('ca', '98', 'default', '2026-12-01', '2026-12-10'), ('ca', 'xh', 'default', '2026-12-11', '2026-12-31')`)

	q.execFile(evergreenSinglePhaseUp)

	if got := phases("uw"); got != "Kj:Always on:1" {
		t.Errorf("evergreen phases = %q, want the one Always on phase", got)
	}
	if got := q.scanString(`SELECT string_agg(id || ':' || coalesce(campaign_type_phase_id, '-'), ',' ORDER BY id)
		FROM posts WHERE campaign_id = 'ce'`); got != "p1:Kj,p2:Kj,p3:Kj,p4:-" {
		t.Errorf("evergreen post phases = %q, want every phased post on Kj", got)
	}
	if n := q.scanInt(`SELECT count(*) FROM campaign_phase_windows WHERE campaign_id = 'ce'`); n != 0 {
		t.Errorf("evergreen phase windows = %d, want the plan dropped", n)
	}

	// Other types are untouched.
	if got := phases("Uk"); got != awareness {
		t.Errorf("awareness phases = %q, want %q", got, awareness)
	}
	if got := q.scanString(`SELECT campaign_type_phase_id FROM posts WHERE id = 'pa'`); got != "xh" {
		t.Errorf("awareness post phase = %q, want xh", got)
	}
	if n := q.scanInt(`SELECT count(*) FROM campaign_phase_windows WHERE campaign_id = 'ca'`); n != 2 {
		t.Errorf("awareness phase windows = %d, want 2", n)
	}
}
