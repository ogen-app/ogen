package journeys

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Edit errors. ErrInvalid wraps a message naming what is wrong, and the step
// when a step is.
var (
	ErrInvalid = errors.New("invalid journey")
	// ErrStatus is a status change the journey's state refuses.
	ErrStatus = errors.New("journey status change refused")
)

// Limits on a journey's steps.
const (
	maxSteps    = 50
	maxWaitDays = 90
)

var (
	journeyKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	stepUIDPattern    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
)

// CreateInput is a new journey.
type CreateInput struct {
	Key, Name, Description string
	Trigger                models.JourneyTrigger
	Actor                  string
}

// Create makes a draft journey with no versions.
func (s *Service) Create(ctx context.Context, in CreateInput) (*models.EmailJourney, error) {
	if !journeyKeyPattern.MatchString(in.Key) {
		return nil, fmt.Errorf("%w: key must be lowercase letters, digits and underscores, starting with a letter, at most 40 characters", ErrInvalid)
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, fmt.Errorf("%w: name is required", ErrInvalid)
	}
	if in.Trigger != models.JourneyWorkspaceCreated {
		return nil, fmt.Errorf("%w: unknown trigger %q", ErrInvalid, in.Trigger)
	}
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	j := &models.EmailJourney{
		ID: id, Key: in.Key, Name: strings.TrimSpace(in.Name), Description: strings.TrimSpace(in.Description),
		Trigger: in.Trigger, Status: models.JourneyDraft, CreatedBy: in.Actor,
	}
	if err := s.d.Journeys.Create(ctx, j); err != nil {
		return nil, err
	}
	return j, nil
}

// SaveInput is a new version of a journey's steps.
type SaveInput struct {
	ID string
	// Base is the version the edit started from (0 before the first save);
	// nil skips the check.
	Base  *int
	Steps []models.JourneyStep
	// Name renames the journey when not empty. Description replaces the
	// description when not nil; an empty one removes it.
	Name        string
	Description *string
	Actor       string
}

// SaveVersion checks the steps and saves them as the journey's next version,
// which becomes current. A step without a uid gets one.
func (s *Service) SaveVersion(ctx context.Context, in SaveInput) (*models.EmailJourney, error) {
	steps, err := s.checkSteps(ctx, in.Steps)
	if err != nil {
		return nil, err
	}
	v := models.JourneyVersion{CreatedAt: s.now(), CreatedBy: in.Actor, Steps: steps}
	var desc *string
	if in.Description != nil {
		desc = new(strings.TrimSpace(*in.Description))
	}
	return s.d.Journeys.SaveVersion(ctx, in.ID, in.Base, v, strings.TrimSpace(in.Name), desc)
}

// SetStatus makes a journey live, pauses it or archives it. Going live needs
// a version with a step; only a live journey pauses; archived is final.
func (s *Service) SetStatus(ctx context.Context, id string, status models.JourneyStatus) (*models.EmailJourney, error) {
	j, err := s.d.Journeys.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.Status == status {
		return j, nil
	}
	if j.Status == models.JourneyArchived {
		return nil, fmt.Errorf("%w: an archived journey stays archived", ErrStatus)
	}
	switch status {
	case models.JourneyLive:
		if cur := j.Current(); cur == nil || len(cur.Steps) == 0 {
			return nil, fmt.Errorf("%w: save a version with a step before going live", ErrStatus)
		}
	case models.JourneyPaused:
		if j.Status != models.JourneyLive {
			return nil, fmt.Errorf("%w: only a live journey can be paused", ErrStatus)
		}
	case models.JourneyArchived:
	default:
		return nil, fmt.Errorf("%w: status must be live, paused or archived", ErrInvalid)
	}
	moved, err := s.d.Journeys.SetStatus(ctx, id, j.Status, status)
	if errors.Is(err, sql.ErrNoRows) {
		// Its status changed since it was read: the change was checked
		// against a state it is no longer in.
		return nil, fmt.Errorf("%w: the journey's status changed; reload it and try again", ErrStatus)
	}
	return moved, err
}

// checkSteps validates the steps and fills in missing uids.
func (s *Service) checkSteps(ctx context.Context, in []models.JourneyStep) ([]models.JourneyStep, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("%w: a version needs at least one step", ErrInvalid)
	}
	if len(in) > maxSteps {
		return nil, fmt.Errorf("%w: at most %d steps", ErrInvalid, maxSteps)
	}
	out := slices.Clone(in)
	seen := map[string]bool{}
	for i := range out {
		step := &out[i]
		if err := s.checkStep(ctx, step); err != nil {
			return nil, fmt.Errorf("%w: step %d: %s", ErrInvalid, i+1, err.Error())
		}
		if step.UID == "" {
			uid, err := models.NewID()
			if err != nil {
				return nil, err
			}
			step.UID = "s-" + uid
		}
		if seen[step.UID] {
			return nil, fmt.Errorf("%w: step %d: uid %q is used twice", ErrInvalid, i+1, step.UID)
		}
		seen[step.UID] = true
	}
	return out, nil
}

// checkStep returns what is wrong with one step. An error from a read is
// reported as such too: the step can't be checked.
func (s *Service) checkStep(ctx context.Context, step *models.JourneyStep) error {
	if step.UID != "" && !stepUIDPattern.MatchString(step.UID) {
		return errors.New("uid must be letters, digits, '-' and '_', at most 40 characters")
	}
	if err := s.checkTemplate(ctx, step); err != nil {
		return err
	}
	if step.Topic != "" {
		topic, err := s.d.Topics.Get(ctx, step.Topic)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !topic.Active()) {
			return fmt.Errorf("unknown or archived topic %q", step.Topic)
		}
		if err != nil {
			return err
		}
	}
	if err := checkTiming(step); err != nil {
		return err
	}
	if step.Skip == nil {
		step.Skip = []models.JourneyRule{}
	}
	for _, r := range step.Skip {
		if err := checkRule(r); err != nil {
			return err
		}
	}
	return nil
}

// checkTiming returns what is wrong with a step's wait and window.
func checkTiming(step *models.JourneyStep) error {
	if w := step.Wait; w.Days < 0 || w.Hours < 0 || w.Hours > 23 || w.Days > maxWaitDays {
		return fmt.Errorf("wait must be 0 to %d days and 0 to 23 hours", maxWaitDays)
	}
	if w := step.Window; w != nil {
		from, ok1 := models.ParseClock(w.From)
		to, ok2 := models.ParseClock(w.To)
		if !ok1 || !ok2 || from == to {
			return errors.New(`window needs different "HH:MM" from and to times`)
		}
	}
	return nil
}

// journeyVars are the template variables a journey step fills: what is known
// about the recipient. A template that needs anything sent with one message
// (a reset link, a report) can't be a journey step.
var journeyVars = []string{"Name", "WorkspaceName", "AppURL", "UnsubscribeURL"}

// checkTemplate returns what stops the step's template going out as a journey
// step: it is unknown, it needs a variable a step can't fill, or it is
// marketing mail on a step with no topic to unsubscribe from.
func (s *Service) checkTemplate(ctx context.Context, step *models.JourneyStep) error {
	tmpl, err := s.d.Templates.GetByKey(ctx, step.TemplateKey)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("unknown template %q", step.TemplateKey)
	}
	if err != nil {
		return err
	}
	for _, v := range slices.Sorted(maps.Keys(tmpl.Variables)) {
		if !slices.Contains(journeyVars, v) {
			return fmt.Errorf("template %q needs %s, which a journey step can't fill", step.TemplateKey, v)
		}
	}
	if tmpl.Kind == models.EmailKindMarketing && step.Topic == "" {
		return fmt.Errorf("template %q is marketing mail: give the step a topic", step.TemplateKey)
	}
	return nil
}

func checkRule(r models.JourneyRule) error {
	if !slices.Contains(models.JourneyRules, r.Rule) {
		return fmt.Errorf("unknown skip rule %q", r.Rule)
	}
	if r.Rule == models.RuleBillingStatusIn {
		if len(r.Params) == 0 {
			return errors.New("billing_status_in needs at least one status")
		}
		return nil
	}
	if len(r.Params) > 0 {
		return fmt.Errorf("skip rule %q takes no params", r.Rule)
	}
	return nil
}
