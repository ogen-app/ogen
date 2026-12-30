package outbox

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/pgtest"
)

// TestCleanupKeepsJourneyStepsUntilTheyRun checks delivered rows past
// retention are deleted, except a journey step whose email isn't logged yet:
// a person still waiting for it.
func TestCleanupKeepsJourneyStepsUntilTheyRun(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO job_outbox (id, kind, payload, dedupe_key, sent_at) VALUES
			('old', 'send_email', '{}', NULL, now() - interval '8 days'),
			('fresh', 'send_email', '{}', NULL, now() - interval '1 day'),
			('waiting', 'send_email', '{}', 'journey:j:s2:u1', now() - interval '30 days'),
			('ran', 'send_email', '{}', 'journey:j:s1:u1', now() - interval '30 days'),
			('lost', 'send_email', '{}', 'journey:j:s3:u2', now() - interval '200 days')`,
		`INSERT INTO email_logs (id, template_id, kind, to_email, status, idempotency_key) VALUES
			('l1', 'welcome', 'transactional', 'a@x.test', 'sent', 'journey:j:s1:u1')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	r := NewRelay(db.DB, nil, RelayConfig{Retention: 7 * 24 * time.Hour})
	r.cleanup(ctx)
	var kept []string
	if err := db.NewRaw(`SELECT id FROM job_outbox ORDER BY id`).Scan(ctx, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || kept[0] != "fresh" || kept[1] != "waiting" {
		t.Fatalf("kept = %v, want [fresh waiting]", kept)
	}
}
