package queues

import (
	"reflect"
	"testing"
	"time"

	"google.golang.org/protobuf/types/descriptorpb"

	jobsv1 "github.com/ogen-app/ogen/gen/jobs/v1"
	"github.com/ogen-app/ogen/src/domain/models"
)

// TestEnqueueRequestCoversEveryEnqueuedKind checks that each kind ogen
// enqueues converts to the jobs.v1 args field of the same name, so
// river-service runs it under the kind ogen asked for.
func TestEnqueueRequestCoversEveryEnqueuedKind(t *testing.T) {
	campaign := "c1"
	kinds := []JobArgs{
		SubmitPostTask{PostID: "p1"},
		PollZernioStatusTask{PostID: "p1", PublisherPostID: "z1"},
		CancelZernioJobTask{PostID: "p1", Target: CancelTargetDraft, Actor: "u1"},
		WithdrawZernioPostTask{PublisherPostID: "z1", PostID: "p1", TenantID: "t1", Reason: WithdrawReasonPostDeleted, Actor: "u1"},
		PostFirstCommentTask{PostID: "p1", PublisherPostID: "z1"},
		BootstrapZernioProfileTask{TenantID: "t1"},
		TeardownZernioProfileTask{TenantID: "t1", Reason: TeardownReasonTrialUnpaid},
		ExpiringConnectionsTenantTask{TenantID: "t1", ProfileID: "p1"},
		SendEmailTask{UserID: "u1", TenantID: "t1", TemplateKey: "welcome", EmailKind: models.EmailKindTransactional, IdempotencyKey: "welcome:u1", Vars: map[string]string{"a": "b"}},
		NotifyHarborTenantRegisteredTask{TenantID: "t1"},
		NotifyHarborReceiptReceivedTask{ResendEmailID: "e1"},
		ProcessPDFTask{AssetID: "a1", TenantID: "t1", OriginalName: "x.pdf", MimeType: "application/pdf"},
		ProcessDocumentTask{AssetID: "a1", TenantID: "t1", StorageKey: "k"},
		ProcessURLTask{AssetID: "a1", TenantID: "t1", SourceURL: "https://example.com", Refresh: true},
		ProcessImageTask{AssetID: "a1", TenantID: "t1", RunKey: "run-1", PinnedModel: "m"},
		ProcessAudioTask{AssetID: "a1", TenantID: "t1", RunKey: "run-1"},
		ReembedImageTask{AssetID: "a1", TenantID: "t1"},
		AnalyzeAssetTask{TenantID: "t1", AssetID: "a1", CampaignID: &campaign, Reason: "ingested"},
		ReanalyzeCampaignTask{TenantID: "t1", CampaignID: "c1"},
		DistillBrandTask{TenantID: "t1", RunID: "r1"},
		DistillAssetIdeasTask{TenantID: "t1", RunID: "r1"},
		BuildWeeklyReportTask{TenantID: "t1", WeekStart: "2026-10-26"},
		BroadcastDispatchTask{BroadcastID: "b1", Cursor: "c1", RunID: "r1"},
	}
	for _, args := range kinds {
		t.Run(args.Kind(), func(t *testing.T) {
			req, err := enqueueRequest(args, nil)
			if err != nil {
				t.Fatalf("enqueueRequest: %v", err)
			}
			msg := req.ProtoReflect()
			field := msg.WhichOneof(msg.Descriptor().Oneofs().ByName("args"))
			if field == nil || string(field.Name()) != args.Kind() {
				t.Fatalf("args field = %v, want %s", field, args.Kind())
			}
			if _, ok := riverKinds[args.Kind()]; !ok && !postRiverKinds[args.Kind()] {
				t.Errorf("RetireRiver can't move a River %s job", args.Kind())
			}
		})
	}
}

// postRiverKinds were added after River was retired, so no River job of
// theirs can be left to move.
var postRiverKinds = map[string]bool{NotifyHarborReceiptKind: true, ExpiringConnectionsTenantKind: true, BroadcastDispatchKind: true}

func TestEnqueueRequestFields(t *testing.T) {
	at := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	req, err := enqueueRequest(SendEmailTask{
		UserID: "u1", TemplateKey: "drip_day2", EmailKind: models.EmailKindMarketing,
		IdempotencyKey: "drip_day2:u1", Vars: map[string]string{"k": "v"},
	}, &EnqueueOpts{ScheduledAt: at})
	if err != nil {
		t.Fatal(err)
	}
	if !req.GetScheduledAt().AsTime().Equal(at) {
		t.Errorf("scheduled_at = %v, want %v", req.GetScheduledAt().AsTime(), at)
	}
	got := req.GetSendEmail()
	if got.GetEmailKind() != "marketing" || got.GetIdempotencyKey() != "drip_day2:u1" || got.GetVars()["k"] != "v" {
		t.Errorf("send_email args = %v", got)
	}

	if _, err := enqueueRequest(CleanupPostLogsTask{}, nil); err == nil {
		t.Error("a periodic kind has no args message, want an error")
	}
}

// TestEnqueueRequestKeepsFieldsMainAdded guards the fields that once had no
// jobs.v1 counterpart: without them a weekly report email went out empty and
// an unpaid-trial teardown ran as a workspace-delete teardown.
func TestEnqueueRequestKeepsFieldsMainAdded(t *testing.T) {
	report := &models.WeeklyReportView{SchemaVersion: 1, Workspace: "Acme", Headline: "12 posts went out"}
	req, err := enqueueRequest(SendEmailTask{UserID: "u1", TemplateKey: "weekly_report", Report: report}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SendEmailTaskFromArgs(req.GetSendEmail())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Report, report) {
		t.Errorf("report = %+v, want %+v", got.Report, report)
	}

	plain, err := SendEmailTaskFromArgs(&jobsv1.SendEmailArgs{UserId: "u1"})
	if err != nil || plain.Report != nil {
		t.Errorf("no report: got %+v, %v", plain.Report, err)
	}
	if _, err := SendEmailTaskFromArgs(&jobsv1.SendEmailArgs{Report: []byte("{")}); err == nil {
		t.Error("a malformed report decoded, want an error")
	}

	// A feedback email's items ride the same field, decoded by template.
	view := &models.FeedbackEmailView{Items: []models.FeedbackEmailItem{{DisplayID: "FB-7", Title: "Export", Label: "Fixed", URL: "u"}}}
	req, err = enqueueRequest(SendEmailTask{UserID: "u1", TemplateKey: "feedback_status", Feedback: view}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err = SendEmailTaskFromArgs(req.GetSendEmail())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Feedback, view) || got.Report != nil {
		t.Errorf("feedback = %+v, report = %+v", got.Feedback, got.Report)
	}

	req, err = enqueueRequest(TeardownZernioProfileTask{TenantID: "t1", Reason: TeardownReasonTrialUnpaid}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := req.GetTeardownZernioProfile().GetReason(); r != TeardownReasonTrialUnpaid {
		t.Errorf("teardown reason = %q", r)
	}

	req, err = enqueueRequest(ExpiringConnectionsTenantTask{TenantID: "t1", ProfileID: "p1"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a := req.GetDetectExpiringConnectionsTenant(); a.GetTenantId() != "t1" || a.GetProfileId() != "p1" {
		t.Errorf("health check args = %v", a)
	}
}

// TestRetireRiverKnowsEveryRelayedKind keeps RetireRiver's kind table in step
// with the contract: a jobs.v1 kind it can't decode would be dropped with
// River at boot, so a pending distill would be lost. A kind the contract
// deprecates has no work left to hand over.
func TestRetireRiverKnowsEveryRelayedKind(t *testing.T) {
	oneof := (&jobsv1.EnqueueRequest{}).ProtoReflect().Descriptor().Oneofs().ByName("args")
	for i := range oneof.Fields().Len() {
		field := oneof.Fields().Get(i)
		if opts, ok := field.Options().(*descriptorpb.FieldOptions); ok && opts.GetDeprecated() {
			continue
		}
		kind := string(field.Name())
		if _, ok := riverKinds[kind]; !ok && !postRiverKinds[kind] {
			t.Errorf("RetireRiver can't move a pending %s job", kind)
		}
	}
}

func TestSendEmailArgsCarryTheBroadcast(t *testing.T) {
	task := SendEmailTask{TemplateKey: "broadcast", EmailKind: models.EmailKindMarketing, IdempotencyKey: "broadcast:b1:c1", ContactID: "c1", Topic: "product_updates", BroadcastID: "b1"}
	m, err := SendEmailArgs(task)
	if err != nil {
		t.Fatal(err)
	}
	back, err := SendEmailTaskFromArgs(m)
	if err != nil || !reflect.DeepEqual(back, task) {
		t.Fatalf("round trip = %+v, %v; want %+v", back, err, task)
	}
}
