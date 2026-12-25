package queues

import (
	"slices"
	"testing"
)

// TestMaintenanceTasksMatchTheContract keeps ogen's MaintenanceService task
// names in step with the sweeps jobrpc.v1 lists.
func TestMaintenanceTasksMatchTheContract(t *testing.T) {
	var got []string
	for k := range MaintenanceTasks(Deps{}) {
		got = append(got, k)
	}
	slices.Sort(got)
	want := []string{
		"assess_due_posts", "backfill_asset_analyses", "backfill_display_copies", "billing_webhook_events_sweep", "cleanup_email_logs", "cleanup_feedback_attachments", "cleanup_login_security", "cleanup_notifications", "cleanup_plugin_pairings", "cleanup_post_logs",
		"cleanup_zernio_connect_sessions", "detect_manual_publish_due", "expire_brand_distills", "feedback_reply_emails", "reconcile_scheduled_posts",
		"sweep_connect_invites", "sweep_pending_uploads",
	}
	if !slices.Equal(got, want) {
		t.Errorf("maintenance tasks = %v, want %v", got, want)
	}
	// With no repositories wired, every sweep is a no-op rather than a crash.
	for name, run := range MaintenanceTasks(Deps{}) {
		if err := run(t.Context()); err != nil {
			t.Errorf("%s with no deps: %v", name, err)
		}
	}
}
