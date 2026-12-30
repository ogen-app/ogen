package repository_test

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func TestJourneyFacts(t *testing.T) {
	db := openMigratedDB(t)
	ctx := t.Context()
	facts := repository.NewJourneyFacts(db)
	for _, q := range []string{
		`INSERT INTO tenants (id, name, slug, tier_id) VALUES ('busy', 'Busy', 'busy', 'default'), ('new', 'New', 'new', 'default')`,
		`INSERT INTO tenants (id, name, slug, tier_id, complimentary) VALUES ('comp', 'Comp', 'comp', 'default', TRUE)`,
		`INSERT INTO social_accounts (id, platform, profile_id, connected_at, last_synced_at, tenant_id) VALUES ('sa1', 'x', 'p', now(), now(), 'busy')`,
		`INSERT INTO social_accounts (id, platform, profile_id, connected_at, last_synced_at, tenant_id, deleted_at) VALUES ('sa2', 'x', 'p', now(), now(), 'new', now())`,
		`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id) VALUES ('c1', 'C', 'awareness', 'u', 'busy')`,
		`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id, deleted_at) VALUES ('c2', 'C', 'awareness', 'u', 'new', now())`,
		`INSERT INTO posts (id, campaign_id, title, status, tenant_id, created_by) VALUES ('p1', 'c1', 'P', 'published', 'busy', 'u'), ('p2', 'c2', 'P', 'draft', 'new', 'u')`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, tc := range []struct {
		tenant string
		rule   models.JourneyRule
		want   bool
	}{
		{"busy", models.JourneyRule{Rule: models.RuleHasConnectedAccount}, true},
		{"new", models.JourneyRule{Rule: models.RuleHasConnectedAccount}, false},
		{"busy", models.JourneyRule{Rule: models.RuleHasCampaign}, true},
		{"new", models.JourneyRule{Rule: models.RuleHasCampaign}, false},
		{"busy", models.JourneyRule{Rule: models.RuleHasPublishedPost}, true},
		{"new", models.JourneyRule{Rule: models.RuleHasPublishedPost}, false},
		{"comp", models.JourneyRule{Rule: models.RuleBillingStatusIn, Params: []string{"complimentary"}}, true},
		{"new", models.JourneyRule{Rule: models.RuleBillingStatusIn, Params: []string{"not_required", "active"}}, true},
		{"new", models.JourneyRule{Rule: models.RuleBillingStatusIn, Params: []string{"active"}}, false},
		{"gone", models.JourneyRule{Rule: models.RuleBillingStatusIn, Params: []string{"not_required"}}, false},
	} {
		got, err := facts.Matches(ctx, tc.tenant, tc.rule)
		if err != nil || got != tc.want {
			t.Errorf("%s %v = %v, %v; want %v", tc.tenant, tc.rule, got, err, tc.want)
		}
	}
	if _, err := facts.Matches(ctx, "busy", models.JourneyRule{Rule: "mood"}); err == nil {
		t.Error("an unknown rule matched without an error")
	}
}
