package server

import (
	"math"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

func countsOf(cs []*feedbackv1.Count) map[string]int32 {
	out := map[string]int32{}
	for _, c := range cs {
		out[c.GetKey()] = c.GetCount()
	}
	return out
}

func TestFeedbackAdminInsights(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	// bob is rejected with a reply; crash gets its first reply.
	if _, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{Ids: []string{fx.ids["bob"]}, Status: "rejected", Reason: "wont_do", Message: "Not for now", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["crash"], Body: "On it", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}

	resp, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	in := resp.GetInsights()
	if in.GetOpen() != 3 || in.GetNew() != 2 || in.GetReceived() != 5 || in.GetReceivedPrevious() != 0 {
		t.Errorf("open %d new %d received %d/%d", in.GetOpen(), in.GetNew(), in.GetReceived(), in.GetReceivedPrevious())
	}
	if in.GetClosed() != 1 || in.GetClosedWithReply() != 1 {
		t.Errorf("closed %d with reply %d", in.GetClosed(), in.GetClosedWithReply())
	}
	// Median of crash (5 days to its reply) and bob (3 days): 4 days.
	if got := in.GetMedianFirstReplySeconds(); math.Abs(float64(got)-4*86400) > 120 {
		t.Errorf("median first reply = %ds, want ~%d", got, 4*86400)
	}
	if in.GetAvgRating() != 5 || in.GetRatingCount() != 1 {
		t.Errorf("rating %v x%d", in.GetAvgRating(), in.GetRatingCount())
	}
	if g := countsOf(in.GetByGroup()); g["Fixture beta"] != 3 || g["other"] != 2 {
		t.Errorf("by group = %v", g)
	}
	if s := countsOf(in.GetBySource()); s["form"] != 5 {
		t.Errorf("by source = %v", s)
	}
	if tags := countsOf(in.GetTopTags()); len(tags) != 1 || tags["calendar"] != 1 {
		t.Errorf("tags = %v", tags)
	}
	if r := countsOf(in.GetRejectReasons()); len(r) != 1 || r["wont_do"] != 1 {
		t.Errorf("reject reasons = %v", r)
	}
	ws := in.GetTopWorkspaces()
	if len(ws) != 2 || ws[0].GetName() != "Acme" || ws[0].GetCount() != 3 || ws[0].GetByType()["bug"] != 2 || ws[1].GetAvgRating() != 5 {
		t.Errorf("workspaces = %v", ws)
	}
	issues := in.GetTopIssues()
	if len(issues) != 1 || issues[0].GetKey() != "CON-700" || issues[0].GetTesters() != 1 || issues[0].GetOpenItems() != 1 || issues[0].GetStateType() != "started" {
		t.Errorf("issues = %v", issues)
	}
	weeks := in.GetWeekly()
	total := int32(0)
	for _, w := range weeks {
		if w.GetWeekStart().AsTime().Weekday() != time.Monday {
			t.Errorf("week starts on %v", w.GetWeekStart().AsTime().Weekday())
		}
		for _, n := range w.GetCounts() {
			total += n
		}
	}
	if len(weeks) < 8 || total != 5 {
		t.Errorf("%d weeks, %d items", len(weeks), total)
	}

	// A range ending on a Monday midnight shows that week and the 7 before.
	monday := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	ranged, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{From: timestamppb.New(monday.AddDate(0, 0, -7)), To: timestamppb.New(monday)})
	if err != nil {
		t.Fatal(err)
	}
	if w := ranged.GetInsights().GetWeekly(); len(w) != 8 || !w[7].GetWeekStart().AsTime().Equal(monday.AddDate(0, 0, -7)) {
		t.Errorf("%d weeks ending %v", len(w), w[len(w)-1].GetWeekStart().AsTime())
	}

	// An issue reads as Harbor synced it last, from whichever item's link.
	dup := fx.item(t, "dup")
	stale := &models.FeedbackIssueLink{TenantScoped: dup.TenantScoped, FeedbackID: dup.ID, Provider: "linear", IssueID: "lin-1", Key: "CON-700",
		URL: "https://linear.app/x", Title: "Zz old title", StateType: "unstarted", StateName: "Todo", SyncedAt: time.Now().AddDate(0, 0, -10)}
	if _, err := fx.db.NewInsert().Model(stale).Exec(tenantctx.WithSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	latest, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if is := latest.GetInsights().GetTopIssues(); len(is) != 1 || is[0].GetTitle() != "Calendar crash" || is[0].GetStateType() != "started" {
		t.Errorf("issues after a stale link = %v", is)
	}

	free, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{TierIds: []string{"fx-free"}})
	if err != nil || free.GetInsights().GetReceived() != 2 {
		t.Errorf("free tier received = %d, %v", free.GetInsights().GetReceived(), err)
	}
	bugs, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{Types: []string{"bug"}})
	if err != nil || bugs.GetInsights().GetReceived() != 3 {
		t.Errorf("bugs received = %d, %v", bugs.GetInsights().GetReceived(), err)
	}
	if _, err := fx.cli.GetInsights(ctx, &feedbackv1.GetInsightsRequest{Types: []string{"rant"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("unknown type: %v", err)
	}
}

func TestFeedbackRepliesAwaitingEmail(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	repo := repository.NewFeedbackAdminRepository(fx.db)
	reply, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["idea"], Body: "Planned for Q1", Actor: adminActor})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["bob"], Body: "Which browser?", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	// A silent reply is never announced, not even by the unread email.
	if _, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["praise"], Body: "Noted", Silent: true, Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	if got, err := repo.RepliesAwaitingEmail(ctx, cutoff, 10); err != nil || len(got) != 0 {
		t.Fatalf("fresh replies: %v, %v", got, err)
	}
	age := func(id string) {
		t.Helper()
		if _, err := fx.db.NewUpdate().Model((*models.FeedbackMessage)(nil)).Set("created_at = now() - interval '25 hours'").
			Where("fbm.feedback_id = ?", id).Exec(tenantctx.WithSystem(ctx)); err != nil {
			t.Fatal(err)
		}
	}
	age(fx.ids["idea"])
	age(fx.ids["bob"])
	age(fx.ids["praise"])
	// crash's reply (2h old in the fixture) isn't due; bob was removed.
	got, err := repo.RepliesAwaitingEmail(ctx, cutoff, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != fx.ids["idea"] || got[0].MemberID != "u-ann" || got[0].ReplyID != reply.GetMessage().GetId() {
		t.Fatalf("awaiting = %+v", got)
	}
	if err := repo.MarkReplyEmailSent(ctx, map[string]time.Time{fx.ids["idea"]: got[0].ReplyAt}); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.RepliesAwaitingEmail(ctx, cutoff, 10); len(got) != 0 {
		t.Errorf("emailed item still due: %+v", got)
	}
	if sent := fx.item(t, "idea").ReplyEmailSentAt; sent == nil || !sent.Equal(got[0].ReplyAt) {
		t.Errorf("stamped %v, want the emailed reply's time %v", sent, got[0].ReplyAt)
	}
	// A reply after the emailed one is due once it ages, though it is older
	// than the moment the email was sent.
	if _, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["idea"], Body: "Now in beta", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.db.NewUpdate().Model((*models.FeedbackMessage)(nil)).Set("created_at = now() - interval '24 hours 59 minutes'").
		Where("fbm.body = 'Now in beta'").Exec(tenantctx.WithSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.RepliesAwaitingEmail(ctx, cutoff, 10); len(got) != 1 || got[0].ReplyBody != "Now in beta" {
		t.Errorf("after a newer reply: %+v", got)
	}
}

func TestFeedbackAdminSettings(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	got, err := fx.cli.GetSettings(ctx, &feedbackv1.GetSettingsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if s := got.GetSettings(); s.GetSignAs() != "{first_name} · Ogen team" || s.GetAttachmentRetentionDays() != 180 || !s.GetPrompts()["first_post"] {
		t.Errorf("defaults = %v", s)
	}
	upd, err := fx.cli.UpdateSettings(ctx, &feedbackv1.UpdateSettingsRequest{Actor: adminActor, Settings: &feedbackv1.FeedbackSettings{
		Prompts: map[string]bool{"day_14": true}, AttachmentRetentionDays: 60, SignAs: "{first_name} from Ogen",
	}})
	if err != nil {
		t.Fatal(err)
	}
	s := upd.GetSettings()
	if s.GetSignAs() != "{first_name} from Ogen" || s.GetAssistantThumbs() || s.GetPrompts()["first_post"] || !s.GetPrompts()["day_14"] || s.GetAttachmentRetentionDays() != 60 {
		t.Errorf("updated = %v", s)
	}
	// The next reply is signed with it.
	reply, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["idea"], Body: "Thanks", Actor: adminActor})
	if err != nil || reply.GetMessage().GetAuthorLabel() != "Serhii from Ogen" {
		t.Errorf("label = %q, %v", reply.GetMessage().GetAuthorLabel(), err)
	}
	if _, err := fx.cli.UpdateSettings(ctx, &feedbackv1.UpdateSettingsRequest{Actor: adminActor, Settings: &feedbackv1.FeedbackSettings{AttachmentRetentionDays: 10, SignAs: "{first_name}"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad retention: %v", err)
	}
}
