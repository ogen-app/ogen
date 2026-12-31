package queues

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

// fakeJourneys answers Due with due and records the steps it advanced.
type fakeJourneys struct {
	due        models.JourneyDue
	dueErr     error
	advanced   []models.JourneyStepRef
	advanceErr error
}

func (f *fakeJourneys) Due(context.Context, models.JourneyStepRef, string) (models.JourneyDue, error) {
	return f.due, f.dueErr
}

func (f *fakeJourneys) Advance(_ context.Context, ref models.JourneyStepRef) error {
	f.advanced = append(f.advanced, ref)
	return f.advanceErr
}

func journeyTask() SendEmailTask {
	return SendEmailTask{
		UserID: "u1", TenantID: "t1", TemplateKey: "welcome", EmailKind: models.EmailKindTransactional,
		IdempotencyKey: "journey:j1:s2:u1", JourneyID: "j1", JourneyStep: "s2",
	}
}

func TestJourneyStepPrepare(t *testing.T) {
	ctx := t.Context()
	logs := &fakeEmailLogRepo{}
	p := newProcessor(nil, newFakeSuppRepo(), logs, "<p>[[ .Name ]] [[ .UnsubscribeURL ]]</p>")
	j := &fakeJourneys{}
	p.Deps.Journeys = j

	// Held: no message, no log.
	j.due = models.JourneyDue{Action: models.JourneyDefer, After: 15 * time.Minute, Reason: "journey paused"}
	prep, err := p.Prepare(ctx, journeyTask())
	if err != nil || prep == nil || prep.Defer != 15*time.Minute || prep.DeferReason != "journey paused" || len(logs.rows) != 0 {
		t.Fatalf("held = %+v, %v (logs %d)", prep, err, len(logs.rows))
	}
	if err := p.Process(ctx, journeyTask()); err == nil {
		t.Fatal("a held step processed locally reported no error, so it would not be retried")
	}

	// Skipped by a rule: logged against the journey, then advanced.
	j.due = models.JourneyDue{Action: models.JourneySettle, Status: models.EmailLogSkippedRule, Advance: true, Reason: models.RuleHasCampaign}
	if prep, err := p.Prepare(ctx, journeyTask()); prep != nil || err != nil {
		t.Fatalf("skipped = %+v, %v", prep, err)
	}
	if l := logs.rows[0]; l.Status != models.EmailLogSkippedRule || l.JourneyID != "j1" || l.JourneyStep != "s2" || l.Error != models.RuleHasCampaign || len(j.advanced) != 1 {
		t.Fatalf("skip log = %+v, advanced %v", l, j.advanced)
	}

	// An advance that fails is retried.
	j.advanceErr = errors.New("outbox down")
	if _, err := p.Prepare(ctx, journeyTask()); err == nil {
		t.Fatal("a failed advance was not reported")
	}
	j.advanceErr = nil

	// Sent as the current version's step: its template, topic and kind.
	j.due = models.JourneyDue{Action: models.JourneySend, Step: &models.JourneyStep{UID: "s2", TemplateKey: "drip_day2", Topic: models.TopicTipsOnboarding}}
	prep, err = p.Prepare(ctx, journeyTask())
	if err != nil || prep == nil || prep.Message.Subject != "Drip" || prep.Log.TemplateID != "drip_day2" || prep.Log.Kind != models.EmailKindMarketing ||
		prep.Log.Topic != models.TopicTipsOnboarding || prep.Message.Headers["List-Unsubscribe"] == "" {
		t.Fatalf("send = %+v, %v", prep, err)
	}
	j.advanced = nil
	if err := p.RecordOutcome(ctx, prep, models.EmailLogSent, "msg", ""); err != nil || len(j.advanced) != 1 || j.advanced[0].StepUID != "s2" || j.advanced[0].UserID != "u1" {
		t.Fatalf("record = %v, advanced %v", err, j.advanced)
	}
	j.advanceErr = errors.New("outbox down")
	if err := p.RecordOutcome(ctx, prep, models.EmailLogSent, "msg", ""); err == nil {
		t.Fatal("a failed advance after a send was not reported")
	}

	// A plain email never asks the journey.
	j.advanced, j.advanceErr = nil, nil
	plain := journeyTask()
	plain.JourneyID, plain.JourneyStep, plain.IdempotencyKey = "", "", "welcome:u1"
	prep, err = p.Prepare(ctx, plain)
	if err != nil || prep == nil || prep.Log.JourneyID != "" {
		t.Fatalf("plain = %+v, %v", prep, err)
	}
	if err := p.RecordOutcome(ctx, prep, models.EmailLogSent, "msg2", ""); err != nil || len(j.advanced) != 0 {
		t.Fatalf("plain record = %v, advanced %v", err, j.advanced)
	}
}

// TestJourneyStepTerminalOutcomes checks a journey step that fails before any
// send still moves the journey on, a step whose recipient is gone ends it, and
// a journey step's log write that fails is retried while plain mail's isn't.
func TestJourneyStepTerminalOutcomes(t *testing.T) {
	ctx := t.Context()
	logs := &fakeEmailLogRepo{}
	p := newProcessor(nil, newFakeSuppRepo(), logs, "<p>[[ .Name ]]</p>")
	j := &fakeJourneys{due: models.JourneyDue{Action: models.JourneySend, Step: &models.JourneyStep{UID: "s2", TemplateKey: "missing"}}}
	p.Deps.Journeys = j

	if prep, err := p.Prepare(ctx, journeyTask()); prep != nil || err != nil {
		t.Fatalf("missing template = %+v, %v", prep, err)
	}
	if l := logs.rows[0]; l.Status != models.EmailLogFailed || l.TemplateID != "missing" || len(j.advanced) != 1 {
		t.Fatalf("failed step = %+v, advanced %v", l, j.advanced)
	}

	gone := journeyTask()
	gone.UserID, gone.IdempotencyKey = "u-gone", "journey:j1:s2:u-gone"
	if prep, err := p.Prepare(ctx, gone); prep != nil || err != nil {
		t.Fatalf("gone recipient = %+v, %v", prep, err)
	}
	if l := logs.rows[1]; l.Status != models.EmailLogLeft || l.UserID != "" || l.IdempotencyKey != gone.IdempotencyKey || len(j.advanced) != 1 {
		t.Fatalf("gone step = %+v, advanced %v", l, j.advanced)
	}

	logs.insertErr = errors.New("db down")
	if _, err := p.Prepare(ctx, journeyTask()); err == nil {
		t.Fatal("a journey step's failed log write was not retried")
	}
	plain := journeyTask()
	plain.JourneyID, plain.JourneyStep, plain.IdempotencyKey, plain.TemplateKey = "", "", "x:u1", "missing"
	if _, err := p.Prepare(ctx, plain); err != nil {
		t.Fatalf("plain mail's failed log write = %v, want it swallowed", err)
	}
}
