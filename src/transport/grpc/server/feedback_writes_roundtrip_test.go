package server

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

var adminActor = &feedbackv1.Actor{Kind: "admin", Email: "serhii@ogen.app", Name: "Serhii Herasymov"}

func (fx *feedbackFixture) item(t *testing.T, name string) models.Feedback {
	t.Helper()
	var f models.Feedback
	if err := fx.db.NewSelect().Model(&f).Where("fb.id = ?", fx.ids[name]).Scan(tenantctx.WithSystem(t.Context())); err != nil {
		t.Fatal(err)
	}
	return f
}

func (fx *feedbackFixture) timelineKinds(t *testing.T, name string) []string {
	t.Helper()
	resp, err := fx.cli.GetFeedback(t.Context(), &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: fx.ids[name]}})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range resp.GetTimeline() {
		switch {
		case e.GetMessage() != nil && e.GetMessage().GetInternal():
			kinds = append(kinds, "note")
		case e.GetMessage() != nil:
			kinds = append(kinds, "reply")
		default:
			kinds = append(kinds, e.GetEvent().GetKind())
		}
	}
	return kinds
}

func TestFeedbackAdminSetStatus(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	dupBefore := fx.item(t, "dup")

	resp, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{
		Ids: []string{fx.ids["crash"], "missing"}, Status: "done", Message: "Fixed in 1.4", Actor: adminActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.GetUpdated()) != 1 || resp.GetUpdated()[0].GetStatus() != "done" || resp.GetUpdated()[0].GetClosedAt() == nil {
		t.Fatalf("updated = %v", resp.GetUpdated())
	}
	if len(resp.GetSkipped()) != 1 || resp.GetSkipped()[0].GetReason() != "not_found" {
		t.Errorf("skipped = %v", resp.GetSkipped())
	}
	crash := fx.item(t, "crash")
	if crash.FirstReplyAt == nil || crash.StatusChangedByKind != "admin" || !crash.ActivityAt.After(crash.CreatedAt) {
		t.Errorf("crash = %+v", crash)
	}
	// The duplicate's tester follows the root: their item shows new activity.
	if dup := fx.item(t, "dup"); !dup.ActivityAt.After(dupBefore.ActivityAt) {
		t.Errorf("duplicate not bumped: %v -> %v", dupBefore.ActivityAt, dup.ActivityAt)
	}
	if got := fx.timelineKinds(t, "crash"); !slices.Equal(got, []string{"status", "reply", "note", "status", "reply"}) {
		t.Errorf("timeline = %v", got)
	}
	if want := []string{"u-ann: Fixed: The calendar crashes on drag", "u-cat: Fixed: Calendar crash when dragging"}; !slices.Equal(fx.notified.titles(), want) {
		t.Errorf("notified = %v, want %v", fx.notified.titles(), want)
	}
	if len(fx.emailed.sent) != 2 {
		t.Errorf("emailed = %v", fx.emailed.sent)
	}

	// Reopening clears closed_at and tells nobody.
	fx.notified.sent = nil
	reopened, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{Ids: []string{fx.ids["crash"]}, Status: "in_review", Actor: adminActor})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.GetUpdated()[0].GetClosedAt() != nil || len(fx.notified.sent) != 0 {
		t.Errorf("reopen: closed_at %v, notified %v", reopened.GetUpdated()[0].GetClosedAt(), fx.notified.sent)
	}

	// A Linear-driven move doesn't override an admin's.
	linear, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{
		Ids: []string{fx.ids["crash"], fx.ids["bob"]}, Status: "in_development", Actor: &feedbackv1.Actor{Kind: "linear", Name: "Linear"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(linear.GetSkipped()) != 1 || linear.GetSkipped()[0].GetId() != fx.ids["crash"] || linear.GetSkipped()[0].GetReason() != "skipped_manual_override" {
		t.Errorf("skipped = %v", linear.GetSkipped())
	}
	if len(linear.GetUpdated()) != 1 || linear.GetUpdated()[0].GetStatus() != "in_development" {
		t.Errorf("updated = %v", linear.GetUpdated())
	}

	for _, bad := range []*feedbackv1.SetStatusRequest{
		{Ids: []string{fx.ids["bob"]}, Status: "duplicate", Actor: adminActor},
		{Ids: []string{fx.ids["bob"]}, Status: "rejected", Actor: adminActor},
		{Ids: []string{fx.ids["bob"]}, Status: "done", Actor: &feedbackv1.Actor{Kind: "admin"}},
	} {
		if _, err := fx.cli.SetStatus(ctx, bad); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

func TestFeedbackAdminMarkDuplicate(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	// dup is merged into crash; merging praise into dup lands on crash.
	resp, err := fx.cli.MarkDuplicate(ctx, &feedbackv1.MarkDuplicateRequest{Ids: []string{fx.ids["praise"]}, OriginalId: fx.ids["dup"], Actor: adminActor})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetRoot().GetId() != fx.ids["crash"] || resp.GetUpdated()[0].GetMergedIntoId() != fx.ids["crash"] || resp.GetUpdated()[0].GetStatus() != "duplicate" {
		t.Errorf("merge = %v", resp)
	}
	if got := fx.notified.titles(); !slices.Equal(got, []string{"u-cat: Merged with a report from another tester"}) {
		t.Errorf("notified = %v", got)
	}
	// A Linear-driven merge leaves an item an admin moved, and its
	// duplicates, where they are.
	if _, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{Ids: []string{fx.ids["crash"]}, Status: "in_review", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	skipped, err := fx.cli.MarkDuplicate(ctx, &feedbackv1.MarkDuplicateRequest{Ids: []string{fx.ids["crash"]}, OriginalId: fx.ids["idea"], Actor: &feedbackv1.Actor{Kind: "linear", Name: "Linear"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(skipped.GetSkipped()) != 1 || skipped.GetSkipped()[0].GetReason() != "skipped_manual_override" {
		t.Errorf("linear merge = %v", skipped)
	}
	for _, name := range []string{"dup", "praise"} {
		if f := fx.item(t, name); f.MergedIntoID == nil || *f.MergedIntoID != fx.ids["crash"] {
			t.Errorf("%s moved to %v by a skipped merge", name, f.MergedIntoID)
		}
	}
	// Merging crash into its own duplicate is refused.
	if _, err := fx.cli.MarkDuplicate(ctx, &feedbackv1.MarkDuplicateRequest{Ids: []string{fx.ids["crash"]}, OriginalId: fx.ids["dup"], Actor: adminActor}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("into own duplicate: %v", err)
	}
	// Merging crash into idea brings crash's duplicates along: one hop to idea.
	if _, err := fx.cli.MarkDuplicate(ctx, &feedbackv1.MarkDuplicateRequest{Ids: []string{fx.ids["crash"]}, OriginalId: fx.ids["idea"], Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"crash", "dup", "praise"} {
		if f := fx.item(t, name); f.MergedIntoID == nil || *f.MergedIntoID != fx.ids["idea"] {
			t.Errorf("%s merged into %v, want idea", name, f.MergedIntoID)
		}
	}
	if _, err := fx.cli.MarkDuplicate(ctx, &feedbackv1.MarkDuplicateRequest{Ids: []string{fx.ids["bob"]}, OriginalId: "missing", Actor: adminActor}); status.Code(err) != codes.NotFound {
		t.Errorf("missing original: %v", err)
	}
}

func TestFeedbackAdminDeliveryFailureRollsBack(t *testing.T) {
	fx := newFeedbackFixture(t)
	fx.notified.err = errors.New("notifications down")
	before, kinds := fx.item(t, "crash"), fx.timelineKinds(t, "crash")
	if _, err := fx.cli.SetStatus(t.Context(), &feedbackv1.SetStatusRequest{Ids: []string{fx.ids["crash"]}, Status: "done", Message: "Fixed", Actor: adminActor}); err == nil {
		t.Fatal("a write whose delivery failed reported success")
	}
	after := fx.item(t, "crash")
	if after.Status != before.Status || !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("rolled-back write left %s, updated %v -> %v", after.Status, before.UpdatedAt, after.UpdatedAt)
	}
	if got := fx.timelineKinds(t, "crash"); !slices.Equal(got, kinds) {
		t.Errorf("timeline = %v, want %v", got, kinds)
	}
}

func TestFeedbackAdminAssignTagsAndLinks(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	if _, err := fx.cli.Assign(ctx, &feedbackv1.AssignRequest{Ids: []string{fx.ids["bob"], fx.ids["idea"]}, AssigneeEmail: "ira@ogen.app", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	list, err := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{Filter: &feedbackv1.FeedbackFilter{Assignee: "ira@ogen.app"}})
	if err != nil || !slices.Equal(fx.names(list.GetItems()), []string{"idea", "bob"}) {
		t.Errorf("assigned = %v, %v", fx.names(list.GetItems()), err)
	}
	cleared, err := fx.cli.Assign(ctx, &feedbackv1.AssignRequest{Ids: []string{fx.ids["bob"]}, Actor: adminActor})
	if err != nil || cleared.GetUpdated()[0].GetAssigneeEmail() != "" {
		t.Errorf("cleared = %v, %v", cleared, err)
	}

	tagged, err := fx.cli.SetTags(ctx, &feedbackv1.SetTagsRequest{Id: fx.ids["bob"], Tags: []string{"export", "csv", "export"}, Actor: adminActor})
	if err != nil || !slices.Equal(tagged.GetFeedback().GetTags(), []string{"csv", "export"}) {
		t.Errorf("tags = %v, %v", tagged.GetFeedback().GetTags(), err)
	}
	if _, err := fx.cli.SetTags(ctx, &feedbackv1.SetTagsRequest{Id: fx.ids["bob"], Tags: []string{"Export"}, Actor: adminActor}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad tag: %v", err)
	}
	if _, err := fx.cli.SetTags(ctx, &feedbackv1.SetTagsRequest{Id: "missing", Tags: []string{"x"}, Actor: adminActor}); status.Code(err) != codes.NotFound {
		t.Errorf("missing item: %v", err)
	}

	link := func(key, state string) *feedbackv1.IssueLink {
		return &feedbackv1.IssueLink{IssueId: "lin-" + key, Key: key, Url: "https://linear.app/" + key, Title: key, StateType: state}
	}
	setLinks := func(mode string, links ...*feedbackv1.IssueLink) {
		t.Helper()
		if _, err := fx.cli.SetIssueLinks(ctx, &feedbackv1.SetIssueLinksRequest{FeedbackIds: []string{fx.ids["bob"]}, Links: links, Mode: mode, Actor: &feedbackv1.Actor{Kind: "linear"}}); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	setLinks("add", link("CON-801", "backlog"))
	setLinks("add", link("CON-801", "started"), link("CON-802", "unstarted"))
	setLinks("replace", link("CON-802", "completed"))
	got, err := fx.cli.GetFeedback(ctx, &feedbackv1.GetFeedbackRequest{Key: &feedbackv1.GetFeedbackRequest_Id{Id: fx.ids["bob"]}})
	if err != nil {
		t.Fatal(err)
	}
	links := got.GetFeedback().GetSummary().GetIssueLinks()
	if len(links) != 1 || links[0].GetKey() != "CON-802" || links[0].GetStateType() != "completed" {
		t.Errorf("links = %v", links)
	}
	var events []string
	for _, e := range got.GetTimeline() {
		if ev := e.GetEvent(); ev != nil {
			events = append(events, ev.GetKind())
		}
	}
	if want := []string{"assigned", "assigned", "tagged", "issue_linked", "issue_linked", "issue_unlinked"}; !slices.Equal(events, want) {
		t.Errorf("events = %v, want %v", events, want)
	}
	byState, _ := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{Filter: &feedbackv1.FeedbackFilter{IssueStateTypes: []string{"completed"}}})
	if !slices.Equal(fx.names(byState.GetItems()), []string{"bob"}) {
		t.Errorf("by state = %v", fx.names(byState.GetItems()))
	}
	setLinks("remove", &feedbackv1.IssueLink{IssueId: "lin-CON-802"})
	if after, _ := fx.cli.ListFeedback(ctx, &feedbackv1.ListFeedbackRequest{Filter: &feedbackv1.FeedbackFilter{HasIssue: new(true)}}); slices.Contains(fx.names(after.GetItems()), "bob") {
		t.Error("removed link still listed")
	}
}

func TestFeedbackAdminMessages(t *testing.T) {
	fx := newFeedbackFixture(t)
	ctx := t.Context()
	note, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["bob"], Body: "Can't repro", Internal: true, Actor: adminActor})
	if err != nil {
		t.Fatal(err)
	}
	if note.GetMessage().GetAuthorLabel() != "" || len(fx.notified.sent) != 0 || fx.item(t, "bob").FirstReplyAt != nil {
		t.Errorf("note: %v, notified %v", note.GetMessage(), fx.notified.sent)
	}
	reply, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["bob"], Body: "Which browser?", Actor: adminActor})
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetMessage().GetAuthorLabel() != "Serhii · Ogen team" || fx.item(t, "bob").FirstReplyAt == nil {
		t.Errorf("reply = %v", reply.GetMessage())
	}
	// bob was removed from the workspace: nobody to tell.
	if len(fx.notified.sent) != 0 {
		t.Errorf("notified a removed tester: %v", fx.notified.sent)
	}

	id := reply.GetMessage().GetId()
	if _, err := fx.cli.EditMessage(ctx, &feedbackv1.EditMessageRequest{MessageId: id, Body: "x", Actor: &feedbackv1.Actor{Kind: "admin", Email: "ira@ogen.app"}}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("another author: %v", err)
	}
	edited, err := fx.cli.EditMessage(ctx, &feedbackv1.EditMessageRequest{MessageId: id, Body: "Which browser and OS?", Actor: adminActor})
	if err != nil || edited.GetMessage().GetBody() != "Which browser and OS?" || edited.GetMessage().GetEditedAt() == nil {
		t.Errorf("edited = %v, %v", edited, err)
	}
	if _, err := fx.db.NewUpdate().Model((*models.FeedbackMessage)(nil)).Set("created_at = ?", time.Now().Add(-10*time.Minute)).
		Where("fbm.id = ?", id).Exec(tenantctx.WithSystem(ctx)); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.cli.EditMessage(ctx, &feedbackv1.EditMessageRequest{MessageId: id, Body: "late", Actor: adminActor}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("after the window: %v", err)
	}

	// A reply on an item is news to the testers of its duplicates too.
	dupBefore := fx.item(t, "dup")
	if _, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{FeedbackId: fx.ids["crash"], Body: "Looking into it", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	if dup := fx.item(t, "dup"); !dup.ActivityAt.After(dupBefore.ActivityAt) {
		t.Errorf("duplicate not bumped: %v -> %v", dupBefore.ActivityAt, dup.ActivityAt)
	}
	fx.notified.sent = nil

	// A Linear reply whose move an admin's status overrides is still told.
	if _, err := fx.cli.SetStatus(ctx, &feedbackv1.SetStatusRequest{Ids: []string{fx.ids["crash"]}, Status: "in_review", Actor: adminActor}); err != nil {
		t.Fatal(err)
	}
	fx.notified.sent = nil
	linear, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{
		FeedbackId: fx.ids["crash"], Body: "Fix is in progress", NextStatus: "in_development", Actor: &feedbackv1.Actor{Kind: "linear", Name: "Linear"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if linear.GetFeedback().GetStatus() != "in_review" {
		t.Errorf("status = %v, want the admin's in_review kept", linear.GetFeedback().GetStatus())
	}
	if got := fx.notified.titles(); len(got) != 1 || !strings.HasPrefix(got[0], "u-ann: The Ogen team replied") {
		t.Errorf("notified = %v", got)
	}
	fx.notified.sent = nil

	// A reply that rejects the item moves it in the same write.
	resp, err := fx.cli.AddMessage(ctx, &feedbackv1.AddMessageRequest{
		FeedbackId: fx.ids["praise"], Body: "That's how it works by design.", NextStatus: "rejected", Reason: "works_as_intended", Actor: adminActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetFeedback().GetStatus() != "rejected" {
		t.Errorf("status = %v", resp.GetFeedback().GetStatus())
	}
	if got := fx.notified.titles(); !slices.Equal(got, []string{"u-cat: Not planned: Love the planner"}) {
		t.Errorf("notified = %v", got)
	}
}
