package server

import (
	"context"

	"google.golang.org/protobuf/types/known/timestamppb"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

func (s *feedbackAdminService) GetInsights(ctx context.Context, req *feedbackv1.GetInsightsRequest) (*feedbackv1.GetInsightsResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	f := repository.FeedbackInsightsFilter{GroupIDs: req.GetGroupIds(), TierIDs: req.GetTierIds(), Types: req.GetTypes()}
	if req.GetFrom() != nil {
		f.From = req.GetFrom().AsTime()
	}
	if req.GetTo() != nil {
		f.To = req.GetTo().AsTime()
	}
	in, err := a.Insights(ctx, f)
	if err != nil {
		return nil, s.writeError(ctx, "get insights", err)
	}
	out := &feedbackv1.Insights{
		Open: int32(in.Open), New: int32(in.New), Received: int32(in.Received), ReceivedPrevious: int32(in.ReceivedBefore),
		Closed: int32(in.Closed), ClosedWithReply: int32(in.ClosedWithReply),
		MedianFirstReplySeconds: in.MedianFirstReplySeconds, AvgRating: in.AvgRating, RatingCount: int32(in.RatingCount),
		ByGroup: counts(in.ByGroup), BySource: counts(in.BySource), TopTags: counts(in.TopTags), RejectReasons: counts(in.RejectReasons),
	}
	for _, w := range in.Weekly {
		out.Weekly = append(out.Weekly, &feedbackv1.WeekByType{WeekStart: timestamppb.New(w.Start), Counts: int32Map(w.ByType)})
	}
	for _, w := range in.TopWorkspaces {
		out.TopWorkspaces = append(out.TopWorkspaces, &feedbackv1.WorkspaceCount{
			TenantId: w.TenantID, Name: w.Name, Count: int32(w.Count), ByType: int32Map(w.ByType), AvgRating: w.AvgRating,
		})
	}
	for _, i := range in.TopIssues {
		out.TopIssues = append(out.TopIssues, &feedbackv1.IssueCount{
			Key: i.Key, Title: i.Title, Url: i.URL, StateType: i.StateType, Testers: int32(i.Testers), OpenItems: int32(i.OpenItems),
		})
	}
	return &feedbackv1.GetInsightsResponse{Insights: out}, nil
}

func counts(in []repository.FeedbackCount) []*feedbackv1.Count {
	out := make([]*feedbackv1.Count, 0, len(in))
	for _, c := range in {
		out = append(out, &feedbackv1.Count{Key: c.Key, Count: int32(c.Count)})
	}
	return out
}

func int32Map(in map[string]int) map[string]int32 {
	out := make(map[string]int32, len(in))
	for k, v := range in {
		out[k] = int32(v)
	}
	return out
}

func (s *feedbackAdminService) GetSettings(ctx context.Context, _ *feedbackv1.GetSettingsRequest) (*feedbackv1.GetSettingsResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	st, err := a.Settings(ctx)
	if err != nil {
		return nil, s.internal(ctx, "get settings", err)
	}
	return &feedbackv1.GetSettingsResponse{Settings: feedbackSettings(st)}, nil
}

func (s *feedbackAdminService) UpdateSettings(ctx context.Context, req *feedbackv1.UpdateSettingsRequest) (*feedbackv1.UpdateSettingsResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	in := req.GetSettings()
	st, err := a.UpdateSettings(ctx, models.FeedbackSettings{
		Prompts: in.GetPrompts(), AssistantThumbs: in.GetAssistantThumbs(),
		AttachmentRetentionDays: int(in.GetAttachmentRetentionDays()), SignAs: in.GetSignAs(),
	}, feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "update settings", err)
	}
	return &feedbackv1.UpdateSettingsResponse{Settings: feedbackSettings(st)}, nil
}

func feedbackSettings(st models.FeedbackSettings) *feedbackv1.FeedbackSettings {
	return &feedbackv1.FeedbackSettings{
		Prompts: st.Prompts, AssistantThumbs: st.AssistantThumbs,
		AttachmentRetentionDays: int32(st.AttachmentRetentionDays), SignAs: st.SignAs,
		UpdatedAt: timestamppb.New(st.UpdatedAt),
	}
}
