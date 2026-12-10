package database

import (
	"encoding/json"
	"math"
	"testing"
)

const engagementRateUp = "migrations_analytics/20261210120000_engagement_rate_from_counts.up.sql"

// TestEngagementRateFromCounts checks the backfill: stored Zernio percentages
// become interactions ÷ reach on the current row, its per-platform entries and
// the history, 0 when reach is 0, and a second run changes nothing.
func TestEngagementRateFromCounts(t *testing.T) {
	ctx := t.Context()
	db, _ := throwawayDB(t, "engagement_rate")
	if err := MigrateAnalytics(ctx, db); err != nil {
		t.Fatalf("migrate analytics: %v", err)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.DB.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("exec %q: %v", query, err)
		}
	}
	body, err := analyticsMigrations.ReadFile(engagementRateUp)
	if err != nil {
		t.Fatalf("read %s: %v", engagementRateUp, err)
	}

	// The repro post: Zernio's 1.229 is 33 / 2685 * 100.
	exec(`INSERT INTO post_analytics_current
		(tenant_id, post_id, publisher, publisher_post_id, impressions, reach, likes, comments, shares, saves, engagement_rate, platform_analytics)
		VALUES
		('t', 'p1', 'zernio', 'z1', 2685, 1817, 30, 2, 1, 4, 1.229,
		 '[{"platform":"linkedin","analytics":{"impressions":2685,"reach":1817,"likes":30,"comments":2,"shares":1,"engagement_rate":1.229}},
		   {"platform":"x","analytics":{"impressions":50,"reach":0,"likes":5,"engagement_rate":10}},
		   {"platform":"threads","error_message":"scope"}]'),
		('t', 'p2', 'zernio', 'z2', 90, 0, 3, 0, 0, 0, 3.33, '[]')`)
	exec(`INSERT INTO post_analytics_snapshots
		(id, tenant_id, post_id, impressions, reach, likes, comments, shares, engagement_rate)
		VALUES ('s1', 't', 'p1', 2000, 1369, 25, 2, 1, 1.4), ('s2', 't', 'p2', 90, 0, 3, 0, 0, 3.33)`)

	type platformEntry struct {
		Platform  string                     `json:"platform"`
		Analytics map[string]json.RawMessage `json:"analytics"`
	}
	check := func() {
		t.Helper()
		var rate float64
		var raw []byte
		if err := db.DB.QueryRowContext(ctx, `SELECT engagement_rate, platform_analytics FROM post_analytics_current WHERE post_id = 'p1'`).Scan(&rate, &raw); err != nil {
			t.Fatalf("read p1: %v", err)
		}
		if want := 33.0 / 1817; rate != want {
			t.Errorf("p1 engagement_rate = %v, want %v", rate, want)
		}
		var entries []platformEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			t.Fatalf("decode platform_analytics: %v", err)
		}
		if len(entries) != 3 || entries[0].Platform != "linkedin" || entries[1].Platform != "x" || entries[2].Platform != "threads" {
			t.Fatalf("platform_analytics order or length changed: %s", raw)
		}
		var li, x float64
		_ = json.Unmarshal(entries[0].Analytics["engagement_rate"], &li)
		_ = json.Unmarshal(entries[1].Analytics["engagement_rate"], &x)
		if math.Abs(li-33.0/1817) > 1e-12 || x != 0 {
			t.Errorf("platform rates = linkedin %v, x %v; want %v, 0", li, x, 33.0/1817)
		}
		if entries[2].Analytics != nil {
			t.Errorf("an entry without analytics gained some: %s", raw)
		}

		if err := db.DB.QueryRowContext(ctx, `SELECT engagement_rate FROM post_analytics_current WHERE post_id = 'p2'`).Scan(&rate); err != nil {
			t.Fatalf("read p2: %v", err)
		}
		if rate != 0 {
			t.Errorf("p2 (no reach) engagement_rate = %v, want 0", rate)
		}
		for id, want := range map[string]float64{"s1": 28.0 / 1369, "s2": 0} {
			if err := db.DB.QueryRowContext(ctx, `SELECT engagement_rate FROM post_analytics_snapshots WHERE id = $1`, id).Scan(&rate); err != nil {
				t.Fatalf("read %s: %v", id, err)
			}
			if rate != want {
				t.Errorf("snapshot %s engagement_rate = %v, want %v", id, rate, want)
			}
		}
	}

	exec(string(body))
	check()
	exec(string(body))
	check()
}
