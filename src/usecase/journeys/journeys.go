// Package journeys runs automated email sequences, such as the onboarding
// emails a new workspace owner gets.
//
// Steps chain. A trigger enrols a person by scheduling the first step of
// every running journey for it. When a step comes due, its send job asks Due
// what to do: the journey is read again, so a pause or an edit reaches people
// already in it. Once the step has run (sent, failed, or skipped by a rule)
// Advance schedules the next step of the then-current version, waiting from
// that moment. Each person's step is keyed by its uid, so nobody gets a step
// twice and there is no enrolment table.
package journeys

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// PausedRecheck is how often a step of a paused journey checks whether the
// journey is live again.
const PausedRecheck = 15 * time.Minute

// StepEnqueuer schedules journey steps. *queues.Enqueuer implements it.
type StepEnqueuer interface {
	EnqueueJourneyStepTx(ctx context.Context, tx *sql.Tx, job models.JourneyStepJob) error
	EnqueueJourneyStep(ctx context.Context, job models.JourneyStepJob) error
}

// SentLog finds the log row a person's step was settled under.
type SentLog interface {
	GetByIdempotencyKey(ctx context.Context, key string) (*models.EmailLog, error)
}

// TenantStatus reads a workspace's lifecycle status.
type TenantStatus interface {
	GetStatus(ctx context.Context, id string) (string, error)
}

// Deps are what the service reads and writes.
type Deps struct {
	Journeys     repository.EmailJourneyRepository
	Facts        repository.JourneyFacts
	Logs         SentLog
	Tenants      TenantStatus
	Contacts     repository.EmailContactRepository
	Topics       repository.EmailTopicRepository
	Suppressions repository.EmailSuppressionRepository
	Templates    repository.EmailTemplateRepository
	Steps        StepEnqueuer
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Service runs journeys and edits them.
type Service struct {
	d Deps
}

// New returns a journey service.
func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

func (s *Service) now() time.Time { return s.d.Now().UTC() }

// EnrolTx enrols a person in every running journey trigger starts, inside
// tx: each journey's first step is scheduled after its wait, in its window.
// A paused journey enrols too; its first step is held until it is live.
func (s *Service) EnrolTx(ctx context.Context, tx *sql.Tx, trigger models.JourneyTrigger, userID, tenantID string) error {
	js, err := s.d.Journeys.Running(ctx, trigger)
	if err != nil {
		return err
	}
	now := s.now()
	for i := range js {
		cur := js[i].Current()
		if cur == nil || len(cur.Steps) == 0 {
			continue
		}
		if err := s.d.Steps.EnqueueJourneyStepTx(ctx, tx, s.job(&js[i], &cur.Steps[0], userID, tenantID, now)); err != nil {
			return err
		}
	}
	return nil
}

// job is a person's step, due its wait after from, in its window.
func (s *Service) job(j *models.EmailJourney, step *models.JourneyStep, userID, tenantID string, from time.Time) models.JourneyStepJob {
	return models.JourneyStepJob{
		JourneyID: j.ID,
		Step:      *step,
		UserID:    userID,
		TenantID:  tenantID,
		At:        step.Window.Next(from.Add(step.Wait.Duration())),
	}
}

// Advance schedules the step after ref's in the journey's current version,
// waiting from now. A journey no longer running, or one that ends at ref's
// step, schedules nothing. A step scheduled twice is queued once.
func (s *Service) Advance(ctx context.Context, ref models.JourneyStepRef) error {
	j, err := s.d.Journeys.Get(ctx, ref.JourneyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !j.Status.Running() {
		return nil
	}
	next := j.NextStep(ref.StepUID)
	if next == nil {
		return nil
	}
	return s.d.Steps.EnqueueJourneyStep(ctx, s.job(j, next, ref.UserID, ref.TenantID, s.now()))
}

// CurrentStep returns ref's step in the journey's current version, or nil
// when the journey or the step is gone.
func (s *Service) CurrentStep(ctx context.Context, ref models.JourneyStepRef) (*models.JourneyStep, error) {
	j, err := s.d.Journeys.Get(ctx, ref.JourneyID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cur := j.Current()
	if cur == nil {
		return nil, nil
	}
	if i := cur.StepIndex(ref.StepUID); i >= 0 {
		return &cur.Steps[i], nil
	}
	return nil, nil
}

// Due decides what a person's step does now that it has come due.
//
//   - Already settled (a retried job): nothing more, but the next step is
//     scheduled again when the step had run, in case that failed before.
//   - Journey paused: held, and checked again after PausedRecheck.
//   - Journey archived, back to draft or gone: settled as off; the journey
//     ends.
//   - Step removed since it was scheduled: settled as removed; the step now
//     in its place is scheduled.
//   - Outside the step's send window: held until it opens.
//   - An exit rule matches: settled as left; the journey ends.
//   - A skip rule matches: settled as skipped; the next step is scheduled.
//   - Otherwise the current version's step is sent.
func (s *Service) Due(ctx context.Context, ref models.JourneyStepRef, toEmail string) (models.JourneyDue, error) {
	prior, err := s.d.Logs.GetByIdempotencyKey(ctx, models.JourneyIdempotencyKey(ref.JourneyID, ref.StepUID, ref.UserID))
	if err != nil {
		return models.JourneyDue{}, err
	}
	if prior != nil {
		return models.JourneyDue{Action: models.JourneySettle, Advance: stepRan(prior.Status)}, nil
	}

	j, err := s.d.Journeys.Get(ctx, ref.JourneyID)
	if errors.Is(err, sql.ErrNoRows) {
		return settle(models.EmailLogSkippedJourneyOff, false, "journey deleted"), nil
	}
	if err != nil {
		return models.JourneyDue{}, err
	}
	switch j.Status {
	case models.JourneyLive:
	case models.JourneyPaused:
		return models.JourneyDue{Action: models.JourneyDefer, After: PausedRecheck, Reason: "journey paused"}, nil
	default:
		return settle(models.EmailLogSkippedJourneyOff, false, "journey "+string(j.Status)), nil
	}

	cur := j.Current()
	idx := -1
	if cur != nil {
		idx = cur.StepIndex(ref.StepUID)
	}
	if idx < 0 {
		return settle(models.EmailLogSkippedStepRemoved, true, "step removed"), nil
	}
	step := &cur.Steps[idx]

	now := s.now()
	if open := step.Window.Next(now); open.After(now) {
		return models.JourneyDue{Action: models.JourneyDefer, After: open.Sub(now), Reason: "outside the send window"}, nil
	}
	if reason, err := s.exit(ctx, ref.TenantID, step, toEmail); err != nil || reason != "" {
		return settle(models.EmailLogLeft, false, reason), err
	}
	for _, rule := range step.Skip {
		matched, err := s.d.Facts.Matches(ctx, ref.TenantID, rule)
		if err != nil {
			return models.JourneyDue{}, err
		}
		if matched {
			return settle(models.EmailLogSkippedRule, true, rule.Rule), nil
		}
	}
	return models.JourneyDue{Action: models.JourneySend, Step: step}, nil
}

func settle(status models.EmailLogStatus, advance bool, reason string) models.JourneyDue {
	return models.JourneyDue{Action: models.JourneySettle, Status: status, Advance: advance, Reason: reason}
}

// stepRan reports whether a step settled with status had its turn, so the
// journey goes on after it. A step that ended the journey, or that a
// person-level gate skipped, did not.
func stepRan(status models.EmailLogStatus) bool {
	switch status {
	case models.EmailLogSent, models.EmailLogDelivered, models.EmailLogOpened, models.EmailLogClicked,
		models.EmailLogBounced, models.EmailLogComplained, models.EmailLogFailed, models.EmailLogSkippedDisabled,
		models.EmailLogSkippedRule, models.EmailLogSkippedStepRemoved:
		return true
	default:
		return false
	}
}

// exit returns why the journey ends here for the person, or "" when it
// doesn't: their workspace is no longer active, their address is blocked,
// or the step's topic is off for them (an unsubscribe from all marketing
// turns every topic off).
func (s *Service) exit(ctx context.Context, tenantID string, step *models.JourneyStep, toEmail string) (string, error) {
	st, err := s.d.Tenants.GetStatus(ctx, tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return "workspace gone", nil
	}
	if err != nil {
		return "", err
	}
	if st != models.TenantStatusActive {
		return "workspace " + st, nil
	}
	standing, err := s.d.Suppressions.Standing(ctx, toEmail)
	if err != nil {
		return "", err
	}
	if standing.All {
		return "address blocked", nil
	}
	if step.Topic == "" {
		return "", nil
	}
	if standing.Marketing {
		return "unsubscribed from marketing", nil
	}
	topic, err := s.d.Topics.Get(ctx, step.Topic)
	if errors.Is(err, sql.ErrNoRows) {
		return "topic unknown", nil
	}
	if err != nil {
		return "", err
	}
	c, err := s.d.Contacts.GetByEmail(ctx, toEmail)
	if errors.Is(err, sql.ErrNoRows) {
		c, err = models.DefaultContactFor(toEmail), nil
	}
	if err != nil {
		return "", err
	}
	if !c.Subscribed(topic) {
		return "topic off", nil
	}
	return "", nil
}
