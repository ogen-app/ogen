package server

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

func feedbackActor(a *feedbackv1.Actor) feedback.Actor {
	return feedback.Actor{Kind: a.GetKind(), Email: a.GetEmail(), Name: a.GetName()}
}

// writeError maps an admin write's error to its gRPC status.
func (s *feedbackAdminService) writeError(ctx context.Context, op string, err error) error {
	if ve, ok := errors.AsType[*feedback.ValidationError](err); ok {
		return status.Error(codes.InvalidArgument, ve.Error())
	}
	switch {
	case errors.Is(err, feedback.ErrNotFound):
		return status.Error(codes.NotFound, "feedback not found")
	case errors.Is(err, repository.ErrFeedbackMergeIntoSelf),
		errors.Is(err, repository.ErrFeedbackNotAuthor),
		errors.Is(err, repository.ErrFeedbackEditWindow):
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	return s.internal(ctx, op, err)
}

// admin is the write side, Unimplemented when unwired.
func (s *feedbackAdminService) admin() (*feedback.Admin, error) {
	if s.Admin == nil {
		return nil, status.Error(codes.Unimplemented, "feedback writes are not configured")
	}
	return s.Admin, nil
}

func bulkResponse(res feedback.BulkResult) ([]*feedbackv1.FeedbackSummary, []*feedbackv1.Skipped) {
	updated := make([]*feedbackv1.FeedbackSummary, 0, len(res.Updated))
	for i := range res.Updated {
		updated = append(updated, feedbackSummary(&res.Updated[i]))
	}
	skipped := make([]*feedbackv1.Skipped, 0, len(res.Skipped))
	for _, c := range res.Skipped {
		skipped = append(skipped, &feedbackv1.Skipped{Id: c.ID, Reason: c.Skipped})
	}
	return updated, skipped
}

func (s *feedbackAdminService) SetStatus(ctx context.Context, req *feedbackv1.SetStatusRequest) (*feedbackv1.SetStatusResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	res, err := a.SetStatus(ctx, feedback.StatusInput{
		IDs: req.GetIds(), To: models.FeedbackStatus(req.GetStatus()), Reason: req.GetReason(),
		Message: req.GetMessage(), Silent: req.GetSilent(), Actor: feedbackActor(req.GetActor()),
	})
	if err != nil {
		return nil, s.writeError(ctx, "set status", err)
	}
	updated, skipped := bulkResponse(res)
	return &feedbackv1.SetStatusResponse{Updated: updated, Skipped: skipped}, nil
}

func (s *feedbackAdminService) MarkDuplicate(ctx context.Context, req *feedbackv1.MarkDuplicateRequest) (*feedbackv1.MarkDuplicateResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	res, root, err := a.MarkDuplicate(ctx, req.GetIds(), req.GetOriginalId(), req.GetSilent(), feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "mark duplicate", err)
	}
	updated, skipped := bulkResponse(res)
	resp := &feedbackv1.MarkDuplicateResponse{Updated: updated, Skipped: skipped}
	if root != nil {
		resp.Root = feedbackSummary(root)
	}
	return resp, nil
}

func (s *feedbackAdminService) Assign(ctx context.Context, req *feedbackv1.AssignRequest) (*feedbackv1.AssignResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	res, err := a.Assign(ctx, req.GetIds(), req.GetAssigneeEmail(), feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "assign", err)
	}
	updated, skipped := bulkResponse(res)
	return &feedbackv1.AssignResponse{Updated: updated, Skipped: skipped}, nil
}

func (s *feedbackAdminService) SetTags(ctx context.Context, req *feedbackv1.SetTagsRequest) (*feedbackv1.SetTagsResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	row, err := a.SetTags(ctx, req.GetId(), req.GetTags(), feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "set tags", err)
	}
	return &feedbackv1.SetTagsResponse{Feedback: feedbackSummary(row)}, nil
}

func (s *feedbackAdminService) AddMessage(ctx context.Context, req *feedbackv1.AddMessageRequest) (*feedbackv1.AddMessageResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	msg, row, err := a.AddMessage(ctx, feedback.MessageInput{
		FeedbackID: req.GetFeedbackId(), Body: req.GetBody(), Internal: req.GetInternal(),
		NextStatus: models.FeedbackStatus(req.GetNextStatus()), Reason: req.GetReason(),
		Silent: req.GetSilent(), Actor: feedbackActor(req.GetActor()),
	})
	if err != nil {
		return nil, s.writeError(ctx, "add message", err)
	}
	return &feedbackv1.AddMessageResponse{Message: feedbackMessage(msg), Feedback: feedbackSummary(row)}, nil
}

func (s *feedbackAdminService) EditMessage(ctx context.Context, req *feedbackv1.EditMessageRequest) (*feedbackv1.EditMessageResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	msg, err := a.EditMessage(ctx, req.GetMessageId(), req.GetBody(), feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "edit message", err)
	}
	return &feedbackv1.EditMessageResponse{Message: feedbackMessage(msg)}, nil
}

func (s *feedbackAdminService) SetIssueLinks(ctx context.Context, req *feedbackv1.SetIssueLinksRequest) (*feedbackv1.SetIssueLinksResponse, error) {
	a, err := s.admin()
	if err != nil {
		return nil, err
	}
	links := make([]models.FeedbackIssueLink, 0, len(req.GetLinks()))
	for _, l := range req.GetLinks() {
		link := models.FeedbackIssueLink{
			Provider: l.GetProvider(), IssueID: l.GetIssueId(), Key: l.GetKey(), URL: l.GetUrl(),
			Title: l.GetTitle(), StateType: l.GetStateType(), StateName: l.GetStateName(),
		}
		if l.GetSyncedAt() != nil {
			link.SyncedAt = l.GetSyncedAt().AsTime()
		}
		links = append(links, link)
	}
	res, err := a.SetIssueLinks(ctx, req.GetFeedbackIds(), links, repository.FeedbackLinkMode(req.GetMode()), feedbackActor(req.GetActor()))
	if err != nil {
		return nil, s.writeError(ctx, "set issue links", err)
	}
	updated, skipped := bulkResponse(res)
	return &feedbackv1.SetIssueLinksResponse{Updated: updated, Skipped: skipped}, nil
}
