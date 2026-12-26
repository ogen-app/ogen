package connhealth

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestStage(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	const lead = 7

	cases := []struct {
		name string
		s    Snapshot
		want string
	}{
		{"healthy far expiry", Snapshot{Status: "healthy", TokenExpiresAt: new(now.AddDate(0, 0, 30))}, ""},
		{"healthy no expiry", Snapshot{Status: "healthy"}, ""},
		// Auto-refreshed short-lived access token: always near, never a signal.
		{"healthy token expiring in an hour", Snapshot{Status: "healthy", TokenExpiresAt: new(now.Add(time.Hour))}, ""},
		{"healthy within lead window", Snapshot{Status: "healthy", TokenExpiresAt: new(now.AddDate(0, 0, 3))}, ""},
		{"healthy token just lapsed", Snapshot{Status: "healthy", TokenExpiresAt: new(now.Add(-time.Minute))}, ""},
		{"warning status", Snapshot{Status: "warning", TokenExpiresAt: new(now.AddDate(0, 0, 30))}, StageExpiringSoon},
		{"warning with lapsed token", Snapshot{Status: "warning", TokenExpiresAt: new(now.AddDate(0, 0, -1))}, StageExpiringSoon},
		{"error status", Snapshot{Status: "error"}, StageActionRequired},
		{"needs reconnect", Snapshot{Status: "healthy", NeedsReconnect: true}, StageActionRequired},
		{"needs reconnect trumps warning", Snapshot{Status: "warning", NeedsReconnect: true}, StageActionRequired},
		// No status: the token date is all there is to go on.
		{"no status far expiry", Snapshot{TokenExpiresAt: new(now.AddDate(0, 0, 30))}, ""},
		{"no status within lead window", Snapshot{TokenExpiresAt: new(now.AddDate(0, 0, 3))}, StageExpiringSoon},
		{"no status exactly at lead edge", Snapshot{TokenExpiresAt: new(now.AddDate(0, 0, 7))}, StageExpiringSoon},
		{"no status already expired", Snapshot{TokenExpiresAt: new(now.AddDate(0, 0, -1))}, StageActionRequired},
		{"no status no expiry", Snapshot{}, ""},
		// Telegram has no token: only a publish issue needs action.
		{"telegram lapsed token", Snapshot{Platform: "telegram", Status: "error", TokenExpiresAt: new(now.Add(-time.Hour))}, ""},
		{"telegram publish issue", Snapshot{Platform: "telegram", Status: "healthy", PublishIssue: models.PublishIssueBotNotAdmin}, StageActionRequired},
		{"other network keeps token health", Snapshot{Platform: "linkedin", Status: "error"}, StageActionRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Stage(tc.s, now, lead); got != tc.want {
				t.Errorf("Stage = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStageLeadDays(t *testing.T) {
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	in5 := Snapshot{TokenExpiresAt: new(now.AddDate(0, 0, 5))}
	if got := Stage(in5, now, 3); got != "" {
		t.Errorf("5 days out with a 3-day lead = %q, want none", got)
	}
	if got := Stage(in5, now, 0); got != StageExpiringSoon {
		t.Errorf("5 days out with no lead set = %q, want the default 7-day lead's %q", got, StageExpiringSoon)
	}
}

func TestFromAccount(t *testing.T) {
	expires := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	got := FromAccount(models.SocialAccount{
		Platform:       "linkedin",
		HealthStatus:   "warning",
		NeedsReconnect: new(true),
		TokenExpiresAt: &expires,
		PublishIssue:   "x",
	})
	if got.Platform != "linkedin" || got.Status != "warning" || !got.NeedsReconnect || got.TokenExpiresAt != &expires || got.PublishIssue != "x" {
		t.Errorf("FromAccount = %+v", got)
	}
	if FromAccount(models.SocialAccount{}).NeedsReconnect {
		t.Error("an unchecked account doesn't need a reconnect")
	}
}
