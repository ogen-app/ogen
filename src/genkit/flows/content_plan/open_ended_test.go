package content_plan

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// oneCampaign serves a single campaign by id; any other call panics.
type oneCampaign struct {
	repository.CampaignRepository
	c *models.Campaign
}

func (r oneCampaign) GetByID(context.Context, string) (*models.Campaign, error) { return r.c, nil }

// openEndedCampaign is a fully briefed campaign with a start date and no end
// date, its type holding the given phases.
func openEndedCampaign(phases ...models.CampaignTypePhase) *models.Campaign {
	return &models.Campaign{
		ID: "campaign-1", Name: "Always on", Description: "d", TargetPersona: "p", KeyMessages: "k", ToneGuidelines: "t",
		CampaignTypeID:  "evergreen",
		CampaignType:    &models.CampaignType{Phases: phases},
		StartDate:       new(parseTestDate("2026-04-18")),
		TargetPlatforms: models.CampaignPlatforms{{ID: "linkedin"}},
	}
}

func TestValidateInput_OpenEnded(t *testing.T) {
	single := openEndedCampaign(models.CampaignTypePhase{ID: "always", Sequence: 1})
	if _, err := validateInput(t.Context(), single.ID, oneCampaign{c: single}); err != nil {
		t.Fatalf("single-phase with no end date: %v, want accepted", err)
	}

	multi := openEndedCampaign(models.CampaignTypePhase{ID: "a", Sequence: 1}, models.CampaignTypePhase{ID: "b", Sequence: 2})
	_, err := validateInput(t.Context(), multi.ID, oneCampaign{c: multi})
	ve, ok := errors.AsType[*ValidationError](err)
	if !ok || ve.Reason() != CodeEndDateRequired {
		t.Fatalf("multi-phase with no end date: %v, want a ValidationError with reason %s", err, CodeEndDateRequired)
	}
}

func TestResolveScope_OpenEndedPlansTheHorizon(t *testing.T) {
	c := openEndedCampaign(models.CampaignTypePhase{ID: "always", Sequence: 1})
	c.EstimatedPostCount, c.GoalCadence = new(3), "week"

	scope := resolveScope(c, nil, time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC))
	if got := scope.start.Format(time.DateOnly); got != "2026-12-11" {
		t.Errorf("start = %s, want today, 2026-12-11", got)
	}
	if got := scope.end.Format(time.DateOnly); got != "2027-01-07" {
		t.Errorf("end = %s, want four weeks on, 2027-01-07", got)
	}
	if scope.count != 12 {
		t.Errorf("count = %d, want 3 a week × 4 weeks = 12", scope.count)
	}

	early := resolveScope(c, nil, time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC))
	if got := early.start.Format(time.DateOnly); got != "2026-04-18" {
		t.Errorf("before launch start = %s, want the start date, 2026-04-18", got)
	}
}
