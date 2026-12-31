package server

import (
	"context"
	"errors"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/journeys"
)

const (
	defaultJourneyPeoplePageSize = 50
	maxJourneyPeoplePageSize     = 200
)

func (s *marketingAdminService) ListJourneys(ctx context.Context, req *emailv1.ListJourneysRequest) (*emailv1.ListJourneysResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	js, err := s.d.JourneyRepo.List(ctx, req.GetIncludeArchived())
	if err != nil {
		return nil, s.internal(ctx, "list journeys", err)
	}
	ids := make([]string, len(js))
	for i := range js {
		ids[i] = js[i].ID
	}
	stats, err := s.d.JourneyRepo.Stats(ctx, ids)
	if err != nil {
		return nil, s.internal(ctx, "journey stats", err)
	}
	out := &emailv1.ListJourneysResponse{Journeys: make([]*emailv1.Journey, 0, len(js))}
	for i := range js {
		out.Journeys = append(out.Journeys, journeyProto(&js[i], stats[js[i].ID]))
	}
	return out, nil
}

func (s *marketingAdminService) GetJourney(ctx context.Context, req *emailv1.GetJourneyRequest) (*emailv1.GetJourneyResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	j, err := s.d.JourneyRepo.Get(ctx, req.GetId())
	if err != nil {
		return nil, s.notFoundOr(ctx, "get journey", err, "journey not found")
	}
	return s.journeyResponse(ctx, j)
}

// journeyResponse is a journey with its current version's per-step numbers.
func (s *marketingAdminService) journeyResponse(ctx context.Context, j *models.EmailJourney) (*emailv1.GetJourneyResponse, error) {
	stats, err := s.d.JourneyRepo.Stats(ctx, []string{j.ID})
	if err != nil {
		return nil, s.internal(ctx, "journey stats", err)
	}
	steps := stats[j.ID]
	out := &emailv1.GetJourneyResponse{Journey: journeyProto(j, steps)}
	if cur := j.Current(); cur != nil {
		for _, st := range cur.Steps {
			out.StepStats = append(out.StepStats, &emailv1.JourneyStepStats{Uid: st.UID, Stats: journeyStatsProto(steps[st.UID])})
		}
	}
	return out, nil
}

func (s *marketingAdminService) CreateJourney(ctx context.Context, req *emailv1.CreateJourneyRequest) (*emailv1.CreateJourneyResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	j, err := s.d.Journeys.Create(ctx, journeys.CreateInput{
		Key: req.GetKey(), Name: req.GetName(), Description: req.GetDescription(),
		Trigger: models.JourneyTrigger(req.GetTrigger()), Actor: req.GetActorEmail(),
	})
	if err != nil {
		return nil, s.journeyErr(ctx, "create journey", err)
	}
	return &emailv1.CreateJourneyResponse{Journey: journeyProto(j, nil)}, nil
}

func (s *marketingAdminService) SaveJourneyVersion(ctx context.Context, req *emailv1.SaveJourneyVersionRequest) (*emailv1.SaveJourneyVersionResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	steps := make([]models.JourneyStep, 0, len(req.GetSteps()))
	for _, st := range req.GetSteps() {
		steps = append(steps, journeyStepModel(st))
	}
	in := journeys.SaveInput{ID: req.GetId(), Steps: steps, Name: req.GetName(), Description: req.Description, Actor: req.GetActorEmail()}
	if req.BaseVersion != nil {
		in.Base = new(int(req.GetBaseVersion()))
	}
	j, err := s.d.Journeys.SaveVersion(ctx, in)
	if err != nil {
		return nil, s.journeyErr(ctx, "save journey version", err)
	}
	res, err := s.journeyResponse(ctx, j)
	if err != nil {
		return nil, err
	}
	return &emailv1.SaveJourneyVersionResponse{Journey: res.Journey}, nil
}

func (s *marketingAdminService) SetJourneyStatus(ctx context.Context, req *emailv1.SetJourneyStatusRequest) (*emailv1.SetJourneyStatusResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	j, err := s.d.Journeys.SetStatus(ctx, req.GetId(), models.JourneyStatus(req.GetStatus()))
	if err != nil {
		return nil, s.journeyErr(ctx, "set journey status", err)
	}
	res, err := s.journeyResponse(ctx, j)
	if err != nil {
		return nil, err
	}
	return &emailv1.SetJourneyStatusResponse{Journey: res.Journey}, nil
}

func (s *marketingAdminService) ListJourneyVersions(ctx context.Context, req *emailv1.ListJourneyVersionsRequest) (*emailv1.ListJourneyVersionsResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	j, err := s.d.JourneyRepo.Get(ctx, req.GetId())
	if err != nil {
		return nil, s.notFoundOr(ctx, "list journey versions", err, "journey not found")
	}
	out := &emailv1.ListJourneyVersionsResponse{Versions: make([]*emailv1.JourneyVersion, 0, len(j.Versions))}
	for _, v := range slices.Backward(j.Versions) {
		out.Versions = append(out.Versions, &emailv1.JourneyVersion{
			Version: int32(v.Version), CreatedAt: timestamppb.New(v.CreatedAt), CreatedBy: v.CreatedBy, Steps: journeyStepProtos(v.Steps),
		})
	}
	return out, nil
}

func (s *marketingAdminService) ListJourneyPeople(ctx context.Context, req *emailv1.ListJourneyPeopleRequest) (*emailv1.ListJourneyPeopleResponse, error) {
	if s.d.Journeys == nil {
		return nil, status.Error(codes.Unimplemented, "journeys are not wired")
	}
	switch req.GetState() {
	case "", repository.JourneyStateWaiting, repository.JourneyStateSent, repository.JourneyStateSkipped,
		repository.JourneyStateLeft, repository.JourneyStateFailed:
	default:
		return nil, status.Error(codes.InvalidArgument, "state must be waiting, sent, skipped, left or failed")
	}
	if _, err := s.d.JourneyRepo.Get(ctx, req.GetId()); err != nil {
		return nil, s.notFoundOr(ctx, "list journey people", err, "journey not found")
	}
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultJourneyPeoplePageSize
	}
	pageSize = min(pageSize, maxJourneyPeoplePageSize)
	cursorAt, cursorID, err := decodeEmailCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	rows, err := s.d.JourneyRepo.People(ctx, repository.JourneyPeopleQuery{
		JourneyID: req.GetId(), State: req.GetState(), Limit: pageSize + 1, CursorAt: cursorAt, CursorUserID: cursorID,
	})
	if err != nil {
		return nil, s.internal(ctx, "list journey people", err)
	}
	out := &emailv1.ListJourneyPeopleResponse{}
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		last := rows[pageSize-1]
		out.NextPageToken = encodeEmailCursor(last.At, last.UserID)
	}
	for _, p := range rows {
		out.People = append(out.People, &emailv1.JourneyPerson{
			UserId: p.UserID, Email: p.Email, Name: p.Name, TenantId: p.TenantID, TenantName: p.TenantName,
			State: p.State, StepUid: p.StepUID, TemplateKey: p.TemplateKey, At: timestamppb.New(p.At),
		})
	}
	return out, nil
}

// journeyErr maps the journey service's errors.
func (s *marketingAdminService) journeyErr(ctx context.Context, op string, err error) error {
	switch {
	case errors.Is(err, journeys.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, journeys.ErrStatus):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, repository.ErrJourneyVersionConflict):
		return status.Error(codes.FailedPrecondition, "the journey changed since the edit started, or is archived")
	case errors.Is(err, repository.ErrJourneyKeyTaken):
		return status.Error(codes.AlreadyExists, "a journey with that key exists")
	}
	return s.notFoundOr(ctx, op, err, "journey not found")
}

func journeyProto(j *models.EmailJourney, steps repository.JourneyStepStats) *emailv1.Journey {
	p := &emailv1.Journey{
		Id: j.ID, Key: j.Key, Name: j.Name, Description: j.Description, Trigger: string(j.Trigger),
		Status: string(j.Status), CurrentVersion: int32(j.CurrentVersion), Stats: journeyStatsProto(steps.Total()),
		CreatedAt: timestamppb.New(j.CreatedAt), UpdatedAt: timestamppb.New(j.UpdatedAt), CreatedBy: j.CreatedBy,
	}
	if cur := j.Current(); cur != nil {
		p.Steps = journeyStepProtos(cur.Steps)
	}
	return p
}

func journeyStatsProto(s repository.JourneyStats) *emailv1.JourneyStats {
	return &emailv1.JourneyStats{
		Waiting: int32(s.Waiting), Sent: int32(s.Sent), Skipped: int32(s.Skipped), Left: int32(s.Left),
		Failed: int32(s.Failed), Opened: int32(s.Opened), Clicked: int32(s.Clicked),
	}
}

func journeyStepProtos(steps []models.JourneyStep) []*emailv1.JourneyStep {
	out := make([]*emailv1.JourneyStep, 0, len(steps))
	for _, st := range steps {
		p := &emailv1.JourneyStep{
			Uid: st.UID, TemplateKey: st.TemplateKey, Topic: st.Topic,
			Wait: &emailv1.JourneyWait{Days: int32(st.Wait.Days), Hours: int32(st.Wait.Hours)},
		}
		if st.Window != nil {
			p.Window = &emailv1.JourneyWindow{From: st.Window.From, To: st.Window.To}
		}
		for _, r := range st.Skip {
			p.Skip = append(p.Skip, &emailv1.JourneyRule{Rule: r.Rule, Params: r.Params})
		}
		out = append(out, p)
	}
	return out
}

func journeyStepModel(p *emailv1.JourneyStep) models.JourneyStep {
	st := models.JourneyStep{
		UID: p.GetUid(), TemplateKey: p.GetTemplateKey(), Topic: p.GetTopic(),
		Wait: models.JourneyWait{Days: int(p.GetWait().GetDays()), Hours: int(p.GetWait().GetHours())},
	}
	if w := p.GetWindow(); w != nil && (w.GetFrom() != "" || w.GetTo() != "") {
		st.Window = &models.JourneyWindow{From: w.GetFrom(), To: w.GetTo()}
	}
	for _, r := range p.GetSkip() {
		st.Skip = append(st.Skip, models.JourneyRule{Rule: r.GetRule(), Params: r.GetParams()})
	}
	return st
}
