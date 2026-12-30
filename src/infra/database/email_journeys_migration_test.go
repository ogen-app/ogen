package database

import (
	"encoding/json"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

const (
	emailJourneysUp   = "migrations/20261231090001_email_journeys.up.sql"
	emailJourneysDown = "migrations/20261231090001_email_journeys.down.sql"
)

// TestEmailJourneysSeedOnboarding checks the migration seeds the onboarding
// emails as a live journey whose steps match the drip it replaces, and that
// it steps down and up again.
func TestEmailJourneysSeedOnboarding(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "email_journeys")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)

	check := func() {
		t.Helper()
		if got := q.scanString(`SELECT key || '|' || status || '|' || trigger || '|' || current_version FROM email_journeys`); got != "onboarding|live|workspace_created|1" {
			t.Fatalf("seeded journey = %q", got)
		}
		var versions []models.JourneyVersion
		if err := json.Unmarshal([]byte(q.scanString(`SELECT versions::text FROM email_journeys`)), &versions); err != nil {
			t.Fatal(err)
		}
		if len(versions) != 1 || versions[0].Version != 1 || len(versions[0].Steps) != 4 {
			t.Fatalf("versions = %+v", versions)
		}
		var got []string
		for _, s := range versions[0].Steps {
			got = append(got, s.UID+":"+s.TemplateKey+":"+s.Topic+":"+s.Wait.Duration().String())
		}
		want := []string{"s-welcome:welcome::0s", "s-day2:drip_day2:tips_onboarding:48h0m0s", "s-day5:drip_day5:tips_onboarding:72h0m0s", "s-day7:drip_day7:tips_onboarding:48h0m0s"}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("steps = %v, want %v", got, want)
			}
		}
	}
	check()
	q.exec(`INSERT INTO email_logs (id, template_id, kind, to_email, status, journey_id, journey_step) VALUES ('l1', 'welcome', 'transactional', 'a@x.test', 'sent', 'ej-onboarding', 's-welcome')`)

	q.execFile(emailJourneysDown)
	if n := q.scanInt(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'email_logs' AND column_name LIKE 'journey%'`); n != 0 {
		t.Fatalf("after down, email_logs keeps %d journey columns", n)
	}
	q.execFile(emailJourneysUp)
	check()
}
