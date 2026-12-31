package server

import (
	"testing"

	"google.golang.org/grpc/codes"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
)

func TestMarketingAdminJourneys(t *testing.T) {
	cli, db, _ := marketingClient(t)
	ctx := t.Context()

	// The seeded onboarding journey, live at version 1.
	list, err := cli.ListJourneys(ctx, &emailv1.ListJourneysRequest{})
	if err != nil || len(list.Journeys) != 1 {
		t.Fatalf("journeys = %+v, %v", list, err)
	}
	onb := list.Journeys[0]
	if onb.Key != "onboarding" || onb.Status != "live" || onb.CurrentVersion != 1 || len(onb.Steps) != 4 ||
		onb.Steps[1].Topic != "tips_onboarding" || onb.Steps[2].Wait.Days != 3 || onb.Trigger != "workspace_created" {
		t.Fatalf("onboarding = %+v", onb)
	}

	// Create a draft, which can't go live or pause before it has steps.
	_, err = cli.CreateJourney(ctx, &emailv1.CreateJourneyRequest{Key: "Win Back", Name: "x", Trigger: "workspace_created"})
	wantCode(t, "bad key", err, codes.InvalidArgument)
	_, err = cli.CreateJourney(ctx, &emailv1.CreateJourneyRequest{Key: "win_back", Name: "Win back", Trigger: "no_activity_21d"})
	wantCode(t, "bad trigger", err, codes.InvalidArgument)
	_, err = cli.CreateJourney(ctx, &emailv1.CreateJourneyRequest{Key: "onboarding", Name: "Again", Trigger: "workspace_created"})
	wantCode(t, "duplicate key", err, codes.AlreadyExists)
	made, err := cli.CreateJourney(ctx, &emailv1.CreateJourneyRequest{Key: "trial_tips", Name: "Trial tips", Trigger: "workspace_created", ActorEmail: "op@ogen.test"})
	if err != nil || made.Journey.Status != "draft" || made.Journey.CurrentVersion != 0 || made.Journey.CreatedBy != "op@ogen.test" {
		t.Fatalf("create = %+v, %v", made, err)
	}
	id := made.Journey.Id
	_, err = cli.SetJourneyStatus(ctx, &emailv1.SetJourneyStatusRequest{Id: id, Status: "live"})
	wantCode(t, "live with no steps", err, codes.FailedPrecondition)
	_, err = cli.SetJourneyStatus(ctx, &emailv1.SetJourneyStatusRequest{Id: id, Status: "paused"})
	wantCode(t, "pause a draft", err, codes.FailedPrecondition)

	// Save: a bad step is named; a good save is version 1 with uids.
	step := &emailv1.JourneyStep{TemplateKey: "drip_day2", Topic: "tips_onboarding", Wait: &emailv1.JourneyWait{Days: 1},
		Window: &emailv1.JourneyWindow{From: "09:00", To: "17:00"},
		Skip:   []*emailv1.JourneyRule{{Rule: "billing_status_in", Params: []string{"active"}}}}
	_, err = cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, Steps: []*emailv1.JourneyStep{step, {TemplateKey: "nope"}}})
	wantCode(t, "unknown template", err, codes.InvalidArgument)
	saved, err := cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{
		Id: id, BaseVersion: new(int32(0)), Steps: []*emailv1.JourneyStep{step}, Description: new("Tips while on trial"), ActorEmail: "op@ogen.test",
	})
	if err != nil || saved.Journey.CurrentVersion != 1 || saved.Journey.Steps[0].Uid == "" || saved.Journey.Steps[0].Window.From != "09:00" ||
		saved.Journey.Steps[0].Skip[0].Params[0] != "active" || saved.Journey.Description != "Tips while on trial" {
		t.Fatalf("save = %+v, %v", saved, err)
	}
	// A second editor who also opened the draft at version 0 is refused.
	_, err = cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, BaseVersion: new(int32(0)), Steps: []*emailv1.JourneyStep{step}})
	wantCode(t, "draft base taken", err, codes.FailedPrecondition)
	_, err = cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, BaseVersion: new(int32(5)), Steps: []*emailv1.JourneyStep{step}})
	wantCode(t, "stale base", err, codes.FailedPrecondition)
	step.Uid = saved.Journey.Steps[0].Uid
	step.Wait.Days = 2
	// No description keeps it; an empty one removes it.
	v2, err := cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, BaseVersion: new(int32(1)), Steps: []*emailv1.JourneyStep{step}, Name: "Trial tips v2"})
	if err != nil || v2.Journey.CurrentVersion != 2 || v2.Journey.Name != "Trial tips v2" || v2.Journey.Steps[0].Uid != step.Uid || v2.Journey.Description != "Tips while on trial" {
		t.Fatalf("save v2 = %+v, %v", v2, err)
	}
	v3, err := cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, Steps: []*emailv1.JourneyStep{step}, Description: new("")})
	if err != nil || v3.Journey.CurrentVersion != 3 || v3.Journey.Description != "" || v3.Journey.Name != "Trial tips v2" {
		t.Fatalf("save v3 = %+v, %v", v3, err)
	}
	versions, err := cli.ListJourneyVersions(ctx, &emailv1.ListJourneyVersionsRequest{Id: id})
	if err != nil || len(versions.Versions) != 3 || versions.Versions[0].Version != 3 || versions.Versions[2].Steps[0].Wait.Days != 1 ||
		versions.Versions[0].CreatedBy != "" || versions.Versions[2].CreatedBy != "op@ogen.test" {
		t.Fatalf("versions = %+v, %v", versions, err)
	}

	// Live, paused, live, archived; archived is final.
	for _, st := range []string{"live", "paused", "live", "archived"} {
		res, err := cli.SetJourneyStatus(ctx, &emailv1.SetJourneyStatusRequest{Id: id, Status: st})
		if err != nil || res.Journey.Status != st {
			t.Fatalf("status %s = %+v, %v", st, res, err)
		}
	}
	_, err = cli.SetJourneyStatus(ctx, &emailv1.SetJourneyStatusRequest{Id: id, Status: "live"})
	wantCode(t, "revive archived", err, codes.FailedPrecondition)
	_, err = cli.SaveJourneyVersion(ctx, &emailv1.SaveJourneyVersionRequest{Id: id, Steps: []*emailv1.JourneyStep{step}})
	wantCode(t, "save archived", err, codes.FailedPrecondition)
	if all, err := cli.ListJourneys(ctx, &emailv1.ListJourneysRequest{}); err != nil || len(all.Journeys) != 1 {
		t.Fatalf("without archived = %+v, %v", all, err)
	}
	if all, err := cli.ListJourneys(ctx, &emailv1.ListJourneysRequest{IncludeArchived: true}); err != nil || len(all.Journeys) != 2 || all.Journeys[0].Id != id {
		t.Fatalf("with archived = %+v, %v", all, err)
	}
	_, err = cli.GetJourney(ctx, &emailv1.GetJourneyRequest{Id: "nope"})
	wantCode(t, "unknown journey", err, codes.NotFound)

	// People and numbers: Ann waits for her welcome, Bob got his and the
	// day 2 email, and was then skipped at day 5.
	for _, q := range []string{
		`INSERT INTO job_outbox (id, kind, payload, dedupe_key, sent_at) VALUES ('o1', 'send_email',
			'{"scheduledAt": "2027-01-10T10:00:00Z", "sendEmail": {"userId": "u-ann", "tenantId": "t1", "templateKey": "welcome", "journeyId": "ej-onboarding", "journeyStep": "s-welcome"}}',
			'journey:ej-onboarding:s-welcome:u-ann', now())`,
		`INSERT INTO email_logs (id, tenant_id, user_id, template_id, kind, to_email, status, idempotency_key, journey_id, journey_step, created_at, first_opened_at, clicks_count) VALUES
			('l1', 't2', 'u-bob', 'welcome', 'transactional', 'bob@x.test', 'opened', 'journey:ej-onboarding:s-welcome:u-bob', 'ej-onboarding', 's-welcome', '2027-01-01T10:00:00Z', '2027-01-01T11:00:00Z', 0),
			('l2', 't2', 'u-bob', 'drip_day2', 'marketing', 'bob@x.test', 'clicked', 'journey:ej-onboarding:s-day2:u-bob', 'ej-onboarding', 's-day2', '2027-01-03T10:00:00Z', '2027-01-03T11:00:00Z', 2),
			('l3', 't2', 'u-bob', 'drip_day5', 'marketing', 'bob@x.test', 'skipped_rule', 'journey:ej-onboarding:s-day5:u-bob', 'ej-onboarding', 's-day5', '2027-01-06T10:00:00Z', NULL, 0)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	got, err := cli.GetJourney(ctx, &emailv1.GetJourneyRequest{Id: "ej-onboarding"})
	if err != nil || len(got.StepStats) != 4 {
		t.Fatalf("get = %+v, %v", got, err)
	}
	if s := got.Journey.Stats; s.Waiting != 1 || s.Sent != 2 || s.Skipped != 1 || s.Opened != 2 || s.Clicked != 1 {
		t.Fatalf("totals = %+v", s)
	}
	if w := got.StepStats[0]; w.Uid != "s-welcome" || w.Stats.Waiting != 1 || w.Stats.Sent != 1 || w.Stats.Opened != 1 {
		t.Fatalf("welcome stats = %+v", w)
	}
	if d5 := got.StepStats[2].Stats; d5.Skipped != 1 || d5.Sent != 0 {
		t.Fatalf("day 5 stats = %+v", d5)
	}

	page, err := cli.ListJourneyPeople(ctx, &emailv1.ListJourneyPeopleRequest{Id: "ej-onboarding", PageSize: 1})
	if err != nil || len(page.People) != 1 || page.NextPageToken == "" {
		t.Fatalf("people page 1 = %+v, %v", page, err)
	}
	ann := page.People[0]
	if ann.UserId != "u-ann" || ann.State != "waiting" || ann.StepUid != "s-welcome" || ann.Email != "Ann@X.test" || ann.TenantName != "Acme" {
		t.Fatalf("ann = %+v", ann)
	}
	rest, err := cli.ListJourneyPeople(ctx, &emailv1.ListJourneyPeopleRequest{Id: "ej-onboarding", PageSize: 1, PageToken: page.NextPageToken})
	if err != nil || len(rest.People) != 1 || rest.NextPageToken != "" || rest.People[0].UserId != "u-bob" || rest.People[0].State != "skipped" || rest.People[0].StepUid != "s-day5" {
		t.Fatalf("people page 2 = %+v, %v", rest, err)
	}
	waiting, err := cli.ListJourneyPeople(ctx, &emailv1.ListJourneyPeopleRequest{Id: "ej-onboarding", State: "skipped"})
	if err != nil || len(waiting.People) != 1 || waiting.People[0].UserId != "u-bob" {
		t.Fatalf("skipped people = %+v, %v", waiting, err)
	}
	_, err = cli.ListJourneyPeople(ctx, &emailv1.ListJourneyPeopleRequest{Id: "ej-onboarding", State: "lost"})
	wantCode(t, "bad state", err, codes.InvalidArgument)
}
