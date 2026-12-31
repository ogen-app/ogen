package journeys_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"google.golang.org/protobuf/encoding/protojson"

	jobsv1 "github.com/ogen-app/ogen/gen/jobs/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/outbox"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/journeys"
)

const onboarding = "ej-onboarding"

// harness runs the seeded onboarding journey for one workspace owner, Ann
// (u1 in t1), on a migrated database: steps are scheduled through the real
// outbox and run through the real send_email preparation, as river-service
// drives it. The journey's clock is now.
type harness struct {
	t    *testing.T
	db   *bun.DB
	svc  *journeys.Service
	proc *queues.SendEmailProcessor
	repo repository.EmailJourneyRepository
	now  time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	tmpl := repository.NewEmailTemplateRepository(db)
	if _, err := templates.SeedDefaults(ctx, tmpl); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, db: db, repo: repository.NewEmailJourneyRepository(db), now: time.Date(2027, 1, 4, 10, 0, 0, 0, time.UTC)}
	h.exec(`INSERT INTO tenants (id, name, slug, tier_id) VALUES ('t1', 'Acme', 't1', 'default')`)
	h.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a1', 'ann@x.test', 'x', 'Ann')`)
	h.exec(`INSERT INTO users (id, name, email, tenant_id, account_id, role) VALUES ('u1', 'Ann', 'ann@x.test', 't1', 'a1', 'owner')`)

	logs := repository.NewEmailLogRepository(db)
	tenants := repository.NewTenantRepository(db)
	contacts := repository.NewEmailContactRepository(db)
	topics := repository.NewEmailTopicRepository(db)
	supp := repository.NewEmailSuppressionRepository(db)
	h.svc = journeys.New(journeys.Deps{
		Journeys: h.repo, Facts: repository.NewJourneyFacts(db), Logs: logs, Tenants: tenants,
		Contacts: contacts, Topics: topics, Suppressions: supp, Templates: tmpl,
		Steps: queues.NewEnqueuer(outbox.NewWriter(db.DB)),
		Now:   func() time.Time { return h.now },
	})
	h.proc = queues.NewSendEmail(queues.Deps{Tenants: tenants, Email: queues.EmailDeps{
		Templates: tmpl, Suppressions: supp, Logs: logs, Users: repository.NewUserRepository(db),
		Contacts: contacts, Topics: topics, Journeys: h.svc,
		From: "Ogen <hi@ogen.test>", AppBaseURL: "https://app.ogen.test", LinkBaseURL: "https://api.ogen.test",
		LinkSecret: func(context.Context) (string, error) { return "secret", nil },
	}})
	return h
}

func (h *harness) exec(q string, args ...any) {
	h.t.Helper()
	if _, err := h.db.ExecContext(h.t.Context(), q, args...); err != nil {
		h.t.Fatalf("%s: %v", q, err)
	}
}

func (h *harness) enrol() {
	h.t.Helper()
	if err := h.db.RunInTx(h.t.Context(), nil, func(ctx context.Context, tx bun.Tx) error {
		return h.svc.EnrolTx(ctx, tx.Tx, models.JourneyWorkspaceCreated, "u1", "t1")
	}); err != nil {
		h.t.Fatal(err)
	}
}

type pendingStep struct {
	task queues.SendEmailTask
	at   time.Time
}

// pending is the journey steps scheduled and not yet settled, soonest first.
func (h *harness) pending() []pendingStep {
	h.t.Helper()
	rows, err := h.db.QueryContext(h.t.Context(), `
		SELECT payload, COALESCE((payload->>'scheduledAt')::timestamptz, created_at) FROM job_outbox o
		 WHERE dedupe_key LIKE 'journey:%'
		   AND NOT EXISTS (SELECT 1 FROM email_logs l WHERE l.idempotency_key = o.dedupe_key)
		 ORDER BY 2`)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []pendingStep
	for rows.Next() {
		var raw []byte
		var p pendingStep
		if err := rows.Scan(&raw, &p.at); err != nil {
			h.t.Fatal(err)
		}
		req := &jobsv1.EnqueueRequest{}
		if err := protojson.Unmarshal(raw, req); err != nil {
			h.t.Fatal(err)
		}
		if p.task, err = queues.SendEmailTaskFromArgs(req.GetSendEmail()); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// next is the one step waiting, which must be uid due at at.
func (h *harness) next(uid string, at time.Time) queues.SendEmailTask {
	h.t.Helper()
	p := h.pending()
	if len(p) != 1 || p[0].task.JourneyStep != uid || !p[0].at.Equal(at) {
		var got []string
		for _, s := range p {
			got = append(got, s.task.JourneyStep+"@"+s.at.Format(time.RFC3339))
		}
		h.t.Fatalf("waiting = %v, want %s@%s", got, uid, at.Format(time.RFC3339))
	}
	return p[0].task
}

// run prepares the step as river-service would at now and, when there is a
// message, records it sent. It returns the prepared email, nil when the step
// settled without one.
func (h *harness) run(task queues.SendEmailTask) *queues.PreparedEmail {
	h.t.Helper()
	ctx := h.t.Context()
	prep, err := h.proc.Prepare(ctx, task)
	if err != nil {
		h.t.Fatalf("prepare %s: %v", task.JourneyStep, err)
	}
	if prep == nil || prep.Defer > 0 {
		return prep
	}
	if err := h.proc.RecordOutcome(ctx, queues.NewPreparedEmail(task, prep.Message), models.EmailLogSent, "msg-"+task.JourneyStep, ""); err != nil {
		h.t.Fatalf("record %s: %v", task.JourneyStep, err)
	}
	return prep
}

// runDue moves the clock to the waiting step uid, due at at, and runs it.
func (h *harness) runDue(uid string, at time.Time) *queues.PreparedEmail {
	h.t.Helper()
	task := h.next(uid, at)
	h.now = at
	return h.run(task)
}

// logged is each logged journey step's uid and status, in order.
func (h *harness) logged() []string {
	h.t.Helper()
	var out []string
	if err := h.db.NewRaw(`SELECT journey_step || ':' || status FROM email_logs WHERE journey_id IS NOT NULL ORDER BY created_at, id`).Scan(h.t.Context(), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) wantLogged(want ...string) {
	h.t.Helper()
	got := h.logged()
	if len(got) != len(want) {
		h.t.Fatalf("logged = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			h.t.Fatalf("logged = %v, want %v", got, want)
		}
	}
}

func (h *harness) journey() *models.EmailJourney {
	h.t.Helper()
	j, err := h.repo.Get(h.t.Context(), onboarding)
	if err != nil {
		h.t.Fatal(err)
	}
	return j
}

// save makes steps the onboarding journey's next version.
func (h *harness) save(steps []models.JourneyStep) {
	h.t.Helper()
	if _, err := h.svc.SaveVersion(h.t.Context(), journeys.SaveInput{ID: onboarding, Base: new(h.journey().CurrentVersion), Steps: steps, Actor: "op@ogen.test"}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) status(s models.JourneyStatus) {
	h.t.Helper()
	if _, err := h.svc.SetStatus(h.t.Context(), onboarding, s); err != nil {
		h.t.Fatal(err)
	}
}

const day = 24 * time.Hour

// TestOnboardingJourneyMatchesTheOldDrip checks the seeded journey sends a new
// owner the welcome email at once and the three onboarding emails on days 2,
// 5 and 7, as the hardcoded drip did, and counts them.
func TestOnboardingJourneyMatchesTheOldDrip(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	t0 := h.now
	h.enrol()

	people, err := h.repo.People(ctx, repository.JourneyPeopleQuery{JourneyID: onboarding, Limit: 10})
	if err != nil || len(people) != 1 || people[0].State != "waiting" || people[0].StepUID != "s-welcome" || !people[0].At.Equal(t0) || people[0].Email != "ann@x.test" || people[0].TenantName != "Acme" {
		t.Fatalf("people after enrol = %+v, %v", people, err)
	}

	welcome := h.runDue("s-welcome", t0)
	if welcome == nil || welcome.Log.Kind != models.EmailKindTransactional || welcome.Message.Headers["List-Unsubscribe"] != "" {
		t.Fatalf("welcome = %+v", welcome)
	}
	day2 := h.runDue("s-day2", t0.Add(2*day))
	if day2 == nil || day2.Log.Kind != models.EmailKindMarketing || day2.Log.Topic != models.TopicTipsOnboarding || day2.Message.Headers["List-Unsubscribe"] == "" {
		t.Fatalf("day 2 = %+v", day2)
	}
	h.runDue("s-day5", t0.Add(5*day))
	h.runDue("s-day7", t0.Add(7*day))
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("after the last step %d steps wait", len(p))
	}
	h.wantLogged("s-welcome:sent", "s-day2:sent", "s-day5:sent", "s-day7:sent")

	stats, err := h.repo.Stats(ctx, []string{onboarding})
	if err != nil {
		t.Fatal(err)
	}
	if s := stats[onboarding]; s["s-day5"].Sent != 1 || s.Total().Sent != 4 || s.Total().Waiting != 0 {
		t.Fatalf("stats = %+v", s)
	}
	people, err = h.repo.People(ctx, repository.JourneyPeopleQuery{JourneyID: onboarding, Limit: 10})
	if err != nil || len(people) != 1 || people[0].State != "sent" || people[0].StepUID != "s-day7" || people[0].TemplateKey != templates.KeyDripDay7 {
		t.Fatalf("people at the end = %+v, %v", people, err)
	}
}

// TestJourneySkipRuleThenExit checks a skip rule skips its step and the next
// one still goes out on time, and that turning the topic off ends the journey.
func TestJourneySkipRuleThenExit(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	steps := h.journey().Current().Steps
	steps[1].Skip = []models.JourneyRule{{Rule: models.RuleHasConnectedAccount}}
	h.save(steps)
	h.exec(`INSERT INTO social_accounts (id, platform, profile_id, connected_at, last_synced_at, tenant_id) VALUES ('sa1', 'x', 'p1', now(), now(), 't1')`)

	h.enrol()
	h.runDue("s-welcome", t0)
	if prep := h.runDue("s-day2", t0.Add(2*day)); prep != nil {
		t.Fatalf("a skipped step prepared %+v", prep)
	}
	h.next("s-day5", t0.Add(5*day))

	h.exec(`UPDATE email_contacts SET topics = '{"tips_onboarding": {"on": false, "source": "user", "at": "2027-01-05T00:00:00Z"}}' WHERE account_id = 'a1'`)
	if prep := h.runDue("s-day5", t0.Add(5*day)); prep != nil {
		t.Fatalf("a step whose topic is off prepared %+v", prep)
	}
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("after leaving, %d steps wait", len(p))
	}
	h.wantLogged("s-welcome:sent", "s-day2:skipped_rule", "s-day5:left")

	// A late retry of an earlier step's outcome doesn't restart the journey
	// past the step it ended at.
	if err := h.svc.Advance(t.Context(), models.JourneyStepRef{JourneyID: onboarding, StepUID: "s-day2", UserID: "u1", TenantID: "t1"}); err != nil {
		t.Fatal(err)
	}
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("a retried advance restarted the journey: %d steps wait", len(p))
	}

	people, err := h.repo.People(t.Context(), repository.JourneyPeopleQuery{JourneyID: onboarding, State: "left", Limit: 10})
	if err != nil || len(people) != 1 || people[0].StepUID != "s-day5" {
		t.Fatalf("left people = %+v, %v", people, err)
	}
}

// TestJourneyPauseHoldsStepsAndResumes checks a paused journey holds a due
// step, resuming sends it, and a retried step is sent once and schedules its
// next step once.
func TestJourneyPauseHoldsStepsAndResumes(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.enrol()
	h.runDue("s-welcome", t0)
	h.status(models.JourneyPaused)

	held := h.runDue("s-day2", t0.Add(2*day))
	if held == nil || held.Defer != journeys.PausedRecheck {
		t.Fatalf("paused step = %+v", held)
	}
	h.now = t0.Add(4 * day)
	task := h.next("s-day2", t0.Add(2*day))
	if held := h.run(task); held == nil || held.Defer == 0 {
		t.Fatalf("still paused, the step = %+v", held)
	}

	h.status(models.JourneyLive)
	if sent := h.run(task); sent == nil || sent.Defer != 0 {
		t.Fatalf("resumed step = %+v", sent)
	}
	// The wait runs from when the held step went out.
	h.next("s-day5", t0.Add(7*day))

	// A retried job sends nothing more and schedules nothing more.
	if again := h.run(task); again != nil {
		t.Fatalf("a retried step prepared %+v", again)
	}
	h.next("s-day5", t0.Add(7*day))
	h.wantLogged("s-welcome:sent", "s-day2:sent")
}

// TestJourneyEditReachesPeopleInIt checks a step removed after it was
// scheduled moves the person to the step now in its place, with that step's
// edited wait, and that a changed send window holds a due step.
func TestJourneyEditReachesPeopleInIt(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.enrol()
	h.runDue("s-welcome", t0)
	h.next("s-day2", t0.Add(2*day))

	cur := h.journey().Current().Steps
	day5, day7 := cur[2], cur[3]
	day5.Wait = models.JourneyWait{Days: 1}
	day7.Window = &models.JourneyWindow{From: "12:00", To: "14:00"}
	h.save([]models.JourneyStep{cur[0], day5, day7})

	if prep := h.runDue("s-day2", t0.Add(2*day)); prep != nil {
		t.Fatalf("a removed step prepared %+v", prep)
	}
	h.runDue("s-day5", t0.Add(3*day))
	// Two days later is 10:00, before the window opens.
	at := t0.Add(5 * day).Add(2 * time.Hour)
	h.next("s-day7", at)

	day7.Window = &models.JourneyWindow{From: "15:00", To: "16:00"}
	h.save([]models.JourneyStep{cur[0], day5, day7})
	if held := h.runDue("s-day7", at); held == nil || held.Defer != 3*time.Hour {
		t.Fatalf("a step outside its new window = %+v", held)
	}
	h.wantLogged("s-welcome:sent", "s-day2:skipped_step_removed", "s-day5:sent")
}

// TestJourneyEnds checks archiving ends scheduled steps, a suspended
// workspace leaves the journey, and an archived journey enrols nobody.
func TestJourneyEnds(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.enrol()
	h.exec(`UPDATE tenants SET status = 'suspended' WHERE id = 't1'`)
	if prep := h.runDue("s-welcome", t0); prep != nil {
		t.Fatalf("a suspended workspace's step prepared %+v", prep)
	}
	h.wantLogged("s-welcome:left")

	h.exec(`UPDATE tenants SET status = 'active' WHERE id = 't1'`)
	h.exec(`DELETE FROM email_logs`)
	h.exec(`DELETE FROM job_outbox`)
	h.enrol()
	h.status(models.JourneyArchived)
	if prep := h.runDue("s-welcome", t0); prep != nil {
		t.Fatalf("an archived journey's step prepared %+v", prep)
	}
	h.wantLogged("s-welcome:skipped_journey_off")
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("after archiving, %d steps wait", len(p))
	}

	h.exec(`DELETE FROM job_outbox`)
	h.enrol()
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("an archived journey enrolled: %d steps", len(p))
	}
}

// TestOldDripJobsRunAsBefore checks a drip step scheduled before journeys
// is sent as it was, and starts no journey steps.
func TestOldDripJobsRunAsBefore(t *testing.T) {
	h := newHarness(t)
	task := queues.SendEmailTask{
		UserID: "u1", TenantID: "t1", TemplateKey: templates.KeyDripDay5, EmailKind: models.EmailKindMarketing,
		Topic: models.TopicTipsOnboarding, IdempotencyKey: templates.KeyDripDay5 + ":u1",
	}
	prep := h.run(task)
	if prep == nil || prep.Log.JourneyID != "" || prep.Message.Headers["List-Unsubscribe"] == "" {
		t.Fatalf("old drip step = %+v", prep)
	}
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("an old drip step scheduled %d journey steps", len(p))
	}
}

// TestSaveJourneyVersionChecksSteps checks a save names the step at fault,
// assigns uids, and refuses an edit that started from an older version.
func TestSaveJourneyVersionChecksSteps(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	for _, bad := range [][]models.JourneyStep{
		nil,
		{{TemplateKey: "nope"}},
		{{TemplateKey: "welcome"}, {TemplateKey: "drip_day2", Topic: "nope"}},
		{{TemplateKey: "welcome", Wait: models.JourneyWait{Hours: 24}}},
		{{TemplateKey: "welcome", Window: &models.JourneyWindow{From: "9", To: "10:00"}}},
		{{TemplateKey: "welcome", Skip: []models.JourneyRule{{Rule: "mood"}}}},
		{{TemplateKey: "welcome", Skip: []models.JourneyRule{{Rule: models.RuleBillingStatusIn}}}},
		{{UID: "a", TemplateKey: "welcome"}, {UID: "a", TemplateKey: "welcome"}},
		{{UID: "a:b", TemplateKey: "welcome"}},
		// Needs a reset link no journey step has.
		{{TemplateKey: "password_reset"}},
		// Marketing mail with no topic to unsubscribe from.
		{{TemplateKey: "drip_day2"}},
	} {
		if _, err := h.svc.SaveVersion(ctx, journeys.SaveInput{ID: onboarding, Steps: bad}); err == nil {
			t.Errorf("saved %+v", bad)
		}
	}
	j, err := h.svc.SaveVersion(ctx, journeys.SaveInput{ID: onboarding, Base: new(1), Name: "Welcome", Steps: []models.JourneyStep{
		{TemplateKey: "welcome"},
		{TemplateKey: "drip_day2", Topic: models.TopicTipsOnboarding, Skip: []models.JourneyRule{{Rule: models.RuleBillingStatusIn, Params: []string{"active"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if cur := j.Current(); j.CurrentVersion != 2 || cur == nil || cur.Version != 2 || cur.Steps[0].UID == "" || cur.Steps[0].UID == cur.Steps[1].UID || j.Name != "Welcome" {
		t.Fatalf("saved = %+v", j)
	}
	if _, err := h.svc.SaveVersion(ctx, journeys.SaveInput{ID: onboarding, Base: new(1), Steps: j.Current().Steps}); !errors.Is(err, repository.ErrJourneyVersionConflict) {
		t.Fatalf("a stale save = %v", err)
	}
}

// TestJourneyReorderPassesStepsAlreadySent checks a reorder that puts a step
// the person already got after the one they wait for moves them past it, so
// the journey doesn't stop there.
func TestJourneyReorderPassesStepsAlreadySent(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.enrol()
	h.runDue("s-welcome", t0)
	cur := h.journey().Current().Steps
	// Day 2 is waiting; it now comes first, then welcome (sent), then day 5.
	h.save([]models.JourneyStep{cur[1], cur[0], cur[2], cur[3]})
	h.runDue("s-day2", t0.Add(2*day))
	h.next("s-day5", t0.Add(5*day))
}

// TestJourneyFailuresAndGoneOwners checks a step that can't render still
// moves the journey on, and an owner whose account is deleted leaves it and
// stops counting as waiting.
func TestJourneyFailuresAndGoneOwners(t *testing.T) {
	h := newHarness(t)
	t0 := h.now
	h.enrol()
	h.runDue("s-welcome", t0)
	h.exec(`UPDATE email_templates SET html = '[[ .NoSuchField ]]' WHERE key = 'drip_day2'`)
	if prep := h.runDue("s-day2", t0.Add(2*day)); prep != nil {
		t.Fatalf("an unrenderable step prepared %+v", prep)
	}
	h.next("s-day5", t0.Add(5*day))

	h.exec(`DELETE FROM users WHERE id = 'u1'`)
	if prep := h.runDue("s-day5", t0.Add(5*day)); prep != nil {
		t.Fatalf("a gone owner's step prepared %+v", prep)
	}
	if p := h.pending(); len(p) != 0 {
		t.Fatalf("a gone owner still waits for %d steps", len(p))
	}
	h.wantLogged("s-welcome:sent", "s-day2:failed", "s-day5:left")
	stats, err := h.repo.Stats(t.Context(), []string{onboarding})
	if err != nil || stats[onboarding].Total().Waiting != 0 || stats[onboarding]["s-day5"].Left != 1 {
		t.Fatalf("stats = %+v, %v", stats, err)
	}
}

// TestJourneyStatusChangeChecksTheStatusItRead checks a status change made
// against a status the journey has since left is refused, so an archived
// journey can't be revived by a resume that read it paused.
func TestJourneyStatusChangeChecksTheStatusItRead(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	if _, err := h.repo.SetStatus(ctx, onboarding, models.JourneyPaused, models.JourneyLive); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a change from a status it isn't in = %v", err)
	}
	if j, err := h.repo.SetStatus(ctx, onboarding, models.JourneyLive, models.JourneyArchived); err != nil || j.Status != models.JourneyArchived {
		t.Fatalf("archive = %+v, %v", j, err)
	}
	if _, err := h.repo.SetStatus(ctx, onboarding, models.JourneyPaused, models.JourneyLive); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("a resume that read the journey paused revived it after it was archived")
	}
}
