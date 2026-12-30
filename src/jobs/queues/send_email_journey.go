package queues

import (
	"context"
	"log/slog"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// JourneySteps runs the journey side of a journey email: what a step does
// when it comes due, and scheduling the step after it once it has run.
// *journeys.Service implements it.
type JourneySteps interface {
	// Due decides what the step does now, resolved against the journey's
	// current version. toEmail is the recipient's current address. An error
	// is transient.
	Due(ctx context.Context, ref models.JourneyStepRef, toEmail string) (models.JourneyDue, error)
	// Advance schedules the step after ref's, if the journey has one and is
	// still running. Scheduling a step twice queues it once.
	Advance(ctx context.Context, ref models.JourneyStepRef) error
	// CurrentStep returns ref's step in the journey's current version, or
	// nil when it has none.
	CurrentStep(ctx context.Context, ref models.JourneyStepRef) (*models.JourneyStep, error)
}

func journeyRef(l models.EmailLog) models.JourneyStepRef {
	return models.JourneyStepRef{JourneyID: l.JourneyID, StepUID: l.JourneyStep, UserID: l.UserID, TenantID: l.TenantID}
}

// prepareJourneyStep asks the journey what a step that came due does before
// any other gate, because a journey's exit rules (a workspace no longer
// active among them) end the journey with a log row of their own. A step to
// send goes through every usual gate as the current version's step: its
// template, topic and kind.
func (p *SendEmailProcessor) prepareJourneyStep(ctx context.Context, t SendEmailTask, skipWhenDisabled bool) (*PreparedEmail, error) {
	rcpt, ok, err := p.resolveRecipient(ctx, t)
	if !ok {
		return nil, err
	}
	base := emailLogBase(t, rcpt.email)
	due, err := p.Deps.Journeys.Due(ctx, journeyRef(base), rcpt.email)
	if err != nil {
		return nil, err // transient (DB)
	}
	switch due.Action {
	case models.JourneyDefer:
		return &PreparedEmail{Log: base, Defer: due.After, DeferReason: due.Reason}, nil
	case models.JourneySettle:
		if due.Status != "" {
			p.writeLog(ctx, base, due.Status, "", due.Reason)
			slog.InfoContext(ctx, "send_email journey step settled", logging.AttrComponent, sendEmailComponent,
				"journey", t.JourneyID, "step", t.JourneyStep, "status", string(due.Status), "reason", due.Reason)
		}
		if due.Advance {
			return nil, p.Deps.Journeys.Advance(ctx, journeyRef(base))
		}
		return nil, nil
	}

	t.TemplateKey, t.Topic, t.EmailKind = due.Step.TemplateKey, due.Step.Topic, due.Step.Kind()
	active, err := tenantIsActive(ctx, p.Tenants, t.TenantID)
	if err != nil || !active {
		return nil, err
	}
	return p.prepareFor(ctx, t, rcpt, skipWhenDisabled)
}

// labelJourneyLog labels an outcome river-service reports with the step it
// sent. The job's args name the template the step had when it was scheduled;
// the step may have changed in a newer version since, and it is the current
// step that was rendered. A failed read keeps the args' labels.
func (p *SendEmailProcessor) labelJourneyLog(ctx context.Context, l *models.EmailLog) {
	step, err := p.Deps.Journeys.CurrentStep(ctx, journeyRef(*l))
	if err != nil || step == nil {
		return
	}
	l.TemplateID, l.Kind = step.TemplateKey, step.Kind()
	l.Topic = ""
	if l.Kind == models.EmailKindMarketing {
		l.Topic = step.Topic
	}
}
