package server

import (
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/journeys"
)

// NewJourneys builds the journey service: signup enrols through it, journey
// emails ask it what a due step does, and Harbor edits journeys with it.
// steps schedules journey steps through the job outbox.
func NewJourneys(db *bun.DB, steps journeys.StepEnqueuer) *journeys.Service {
	return journeys.New(journeys.Deps{
		Journeys:     repository.NewEmailJourneyRepository(db),
		Facts:        repository.NewJourneyFacts(db),
		Logs:         repository.NewEmailLogRepository(db),
		Tenants:      repository.NewTenantRepository(db),
		Contacts:     repository.NewEmailContactRepository(db),
		Topics:       repository.NewEmailTopicRepository(db),
		Suppressions: repository.NewEmailSuppressionRepository(db),
		Templates:    repository.NewEmailTemplateRepository(db),
		Steps:        steps,
	})
}
