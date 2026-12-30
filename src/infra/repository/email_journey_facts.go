package repository

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// JourneyFacts answers a journey step's skip rules about one workspace. The
// queries name the tenant explicitly: a journey step runs outside any
// tenant's scope.
type JourneyFacts interface {
	// Matches reports whether rule holds for the workspace. An unknown rule
	// is an error.
	Matches(ctx context.Context, tenantID string, rule models.JourneyRule) (bool, error)
}

type journeyFacts struct {
	db *bun.DB
}

// NewJourneyFacts returns a Bun-backed JourneyFacts.
func NewJourneyFacts(db *bun.DB) JourneyFacts {
	return &journeyFacts{db: db}
}

// journeyFactSQL is each rule's test, with the workspace's id as its one
// argument.
var journeyFactSQL = map[string]string{
	models.RuleHasConnectedAccount: `EXISTS (SELECT 1 FROM social_accounts WHERE tenant_id = ? AND deleted_at IS NULL AND is_active)`,
	models.RuleHasCampaign:         `EXISTS (SELECT 1 FROM campaigns WHERE tenant_id = ? AND deleted_at IS NULL)`,
	models.RuleHasPublishedPost:    `EXISTS (SELECT 1 FROM posts WHERE tenant_id = ? AND status = 'published')`,
}

func (f *journeyFacts) Matches(ctx context.Context, tenantID string, rule models.JourneyRule) (bool, error) {
	var ok bool
	if rule.Rule == models.RuleBillingStatusIn {
		if len(rule.Params) == 0 {
			return false, nil
		}
		err := f.db.NewRaw(`SELECT COALESCE((SELECT `+billingStatusSQL+` IN (?) FROM tenants tn WHERE tn.id = ?), FALSE)`,
			bun.List(rule.Params), tenantID).Scan(ctx, &ok)
		return ok, err
	}
	q, known := journeyFactSQL[rule.Rule]
	if !known {
		return false, fmt.Errorf("unknown journey rule %q", rule.Rule)
	}
	err := f.db.NewRaw(`SELECT `+q, tenantID).Scan(ctx, &ok)
	return ok, err
}
