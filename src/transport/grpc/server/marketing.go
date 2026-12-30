package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/journeys"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

const (
	defaultContactPageSize = 50
	maxContactPageSize     = 200
	// contactRecentEmails is how many marketing emails GetContact lists.
	contactRecentEmails = 10
	// previewSample is how many matches PreviewAudience shows.
	previewSample = 3
)

// MarketingAdmin is what MarketingAdminService reads and changes.
type MarketingAdmin struct {
	Topics       repository.EmailTopicRepository
	Contacts     repository.EmailContactRepository
	Audiences    repository.EmailAudienceRepository
	Suppressions repository.EmailSuppressionRepository
	Logs         repository.EmailLogRepository
	Groups       repository.TenantGroupRepository
	Weekly       WeeklyReportSwitch
	Prefs        *marketing.Service
	Importer     *marketing.Importer
	// Journeys edits journeys and JourneyRepo reads them with their
	// numbers. A nil Journeys leaves the journey calls Unimplemented.
	Journeys    *journeys.Service
	JourneyRepo repository.EmailJourneyRepository

	// Broadcasts changes broadcasts; BroadcastRepo and BroadcastReport read
	// them and the Sent log; Library holds images and saved blocks.
	Broadcasts      *marketing.Broadcasts
	BroadcastRepo   repository.EmailBroadcastRepository
	BroadcastReport repository.EmailBroadcastReportRepository
	Library         *marketing.Library
}

// WeeklyReportSwitch turns a membership's weekly report on or off.
type WeeklyReportSwitch interface {
	SetOptOut(ctx context.Context, userID string, optOut bool) error
}

// marketingAdminService serves email.v1 MarketingAdminService: Harbor's
// Audience screens. Contacts, topics, audiences and suppressions are global,
// so nothing here is tenant-scoped.
type marketingAdminService struct {
	emailv1.UnimplementedMarketingAdminServiceServer
	d      MarketingAdmin
	emails *emailAdminService
}

// --- Contacts --------------------------------------------------------------

func (s *marketingAdminService) ListContacts(ctx context.Context, req *emailv1.ListContactsRequest) (*emailv1.ListContactsResponse, error) {
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultContactPageSize
	}
	pageSize = min(pageSize, maxContactPageSize)
	cursorAt, cursorID, err := decodeEmailCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	q := contactQuery(req.GetConditions(), req.GetQuery(), req.GetAudienceId())
	q.Limit, q.CursorCreatedAt, q.CursorID = pageSize+1, cursorAt, cursorID
	rows, err := s.d.Contacts.List(ctx, q)
	if err != nil {
		return nil, s.queryErr(ctx, "list contacts", err)
	}
	var next string
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		last := rows[pageSize-1]
		next = encodeEmailCursor(last.CreatedAt, last.ID)
	}
	contacts, err := s.contactProtos(ctx, rows)
	if err != nil {
		return nil, s.internal(ctx, "list contacts", err)
	}
	return &emailv1.ListContactsResponse{Contacts: contacts, NextPageToken: next}, nil
}

func (s *marketingAdminService) CountContacts(ctx context.Context, req *emailv1.CountContactsRequest) (*emailv1.CountContactsResponse, error) {
	counts, err := s.d.Contacts.Count(ctx, contactQuery(req.GetConditions(), req.GetQuery(), req.GetAudienceId()))
	if err != nil {
		return nil, s.queryErr(ctx, "count contacts", err)
	}
	topics, err := s.reachProtos(ctx, counts.Reach)
	if err != nil {
		return nil, s.internal(ctx, "count contacts", err)
	}
	return &emailv1.CountContactsResponse{Total: int32(counts.Total), Topics: topics}, nil
}

func (s *marketingAdminService) GetContact(ctx context.Context, req *emailv1.GetContactRequest) (*emailv1.GetContactResponse, error) {
	contact, err := s.contact(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	lists, err := s.d.Audiences.ListsFor(ctx, contact.Id)
	if err != nil {
		return nil, s.internal(ctx, "contact lists", err)
	}
	supps, err := s.d.Suppressions.ForEmail(ctx, contact.Email)
	if err != nil {
		return nil, s.internal(ctx, "contact suppressions", err)
	}
	logs, err := s.d.Logs.ListForContact(ctx, contact.Id, contactRecentEmails)
	if err != nil {
		return nil, s.internal(ctx, "contact emails", err)
	}
	out := &emailv1.GetContactResponse{Contact: contact}
	for i := range lists {
		out.Lists = append(out.Lists, audienceProto(&lists[i], 0))
	}
	for i := range supps {
		out.Suppressions = append(out.Suppressions, suppressionProto(&supps[i]))
	}
	for i := range logs {
		out.RecentEmails = append(out.RecentEmails, emailSummaryProto(&logs[i]))
	}
	return out, nil
}

func (s *marketingAdminService) UpdateContactTopics(ctx context.Context, req *emailv1.UpdateContactTopicsRequest) (*emailv1.UpdateContactTopicsResponse, error) {
	c, err := s.contactModel(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	err = s.d.Prefs.SetTopics(ctx, c, req.GetTopics(), marketing.Change{Source: models.TopicChoiceOperator, By: req.GetActorEmail()})
	if errors.Is(err, marketing.ErrUnknownTopic) {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err != nil {
		return nil, s.internal(ctx, "update contact topics", err)
	}
	contact, err := s.contact(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return &emailv1.UpdateContactTopicsResponse{Contact: contact}, nil
}

func (s *marketingAdminService) SetContactWeeklyReport(ctx context.Context, req *emailv1.SetContactWeeklyReportRequest) (*emailv1.SetContactWeeklyReportResponse, error) {
	contact, err := s.contact(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	var membership *emailv1.ContactWorkspace
	for _, w := range contact.Workspaces {
		if w.TenantId == req.GetTenantId() && w.Role == models.RoleOwner {
			membership = w
		}
	}
	if membership == nil {
		return nil, status.Error(codes.FailedPrecondition, "the contact doesn't own that workspace")
	}
	if err := s.d.Weekly.SetOptOut(ctx, membership.UserId, !req.GetOn()); err != nil {
		return nil, s.notFoundOr(ctx, "set weekly report", err, "membership not found")
	}
	if contact, err = s.contact(ctx, contact.Id); err != nil {
		return nil, err
	}
	return &emailv1.SetContactWeeklyReportResponse{Contact: contact}, nil
}

func (s *marketingAdminService) UnsubscribeContactFromAll(ctx context.Context, req *emailv1.UnsubscribeContactFromAllRequest) (*emailv1.UnsubscribeContactFromAllResponse, error) {
	c, err := s.contactModel(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	if err := s.d.Prefs.UnsubscribeAll(ctx, c.Email, models.EmailSuppressionSourceOps); err != nil {
		return nil, s.internal(ctx, "unsubscribe contact", err)
	}
	contact, err := s.contact(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return &emailv1.UnsubscribeContactFromAllResponse{Contact: contact}, nil
}

func (s *marketingAdminService) AddContactsToList(ctx context.Context, req *emailv1.AddContactsToListRequest) (*emailv1.AddContactsToListResponse, error) {
	if err := s.staticList(ctx, req.GetAudienceId()); err != nil {
		return nil, err
	}
	n, err := s.d.Audiences.AddMembers(ctx, nil, req.GetAudienceId(), req.GetContactIds(), req.GetActorEmail())
	if err != nil {
		return nil, s.internal(ctx, "add to list", err)
	}
	return &emailv1.AddContactsToListResponse{Added: int32(n)}, nil
}

func (s *marketingAdminService) RemoveContactsFromList(ctx context.Context, req *emailv1.RemoveContactsFromListRequest) (*emailv1.RemoveContactsFromListResponse, error) {
	if err := s.staticList(ctx, req.GetAudienceId()); err != nil {
		return nil, err
	}
	n, err := s.d.Audiences.RemoveMembers(ctx, req.GetAudienceId(), req.GetContactIds())
	if err != nil {
		return nil, s.internal(ctx, "remove from list", err)
	}
	return &emailv1.RemoveContactsFromListResponse{Removed: int32(n)}, nil
}

// staticList checks id names a list whose members are added by hand.
func (s *marketingAdminService) staticList(ctx context.Context, id string) error {
	a, err := s.d.Audiences.Get(ctx, strings.TrimSpace(id))
	if err != nil {
		return s.notFoundOr(ctx, "get list", err, "list not found")
	}
	if !a.Static() {
		return status.Error(codes.FailedPrecondition, "members can only be changed on a static list")
	}
	return nil
}

// --- Topics ----------------------------------------------------------------

func (s *marketingAdminService) ListTopics(ctx context.Context, _ *emailv1.ListTopicsRequest) (*emailv1.ListTopicsResponse, error) {
	topics, err := s.d.Topics.List(ctx, true)
	if err != nil {
		return nil, s.internal(ctx, "list topics", err)
	}
	reach, err := s.d.Contacts.Reach(ctx, repository.ContactQuery{})
	if err != nil {
		return nil, s.internal(ctx, "topic reach", err)
	}
	out := &emailv1.ListTopicsResponse{}
	for i := range topics {
		out.Topics = append(out.Topics, topicProto(&topics[i], reach[topics[i].Key]))
	}
	return out, nil
}

// topicWithReach is a saved topic with the contacts it reaches now; an
// archived topic reaches none.
func (s *marketingAdminService) topicWithReach(ctx context.Context, t *models.EmailTopic) (*emailv1.Topic, error) {
	reach, err := s.d.Contacts.Reach(ctx, repository.ContactQuery{})
	if err != nil {
		return nil, s.internal(ctx, "topic reach", err)
	}
	return topicProto(t, reach[t.Key]), nil
}

// topicKeyPattern is a topic key: a lowercase letter, then letters, digits
// or underscores, 40 at most.
var topicKeyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)

func (s *marketingAdminService) CreateTopic(ctx context.Context, req *emailv1.CreateTopicRequest) (*emailv1.CreateTopicResponse, error) {
	t := &models.EmailTopic{Key: req.GetKey(), Name: strings.TrimSpace(req.GetName()), Description: strings.TrimSpace(req.GetDescription()), SubscribeNew: req.GetSubscribeNew()}
	if !topicKeyPattern.MatchString(t.Key) {
		return nil, status.Error(codes.InvalidArgument, "key must be lowercase letters, digits and underscores, starting with a letter")
	}
	if t.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := s.d.Topics.Create(ctx, t); err != nil {
		if pgCode(err) == pgUniqueViolation {
			return nil, status.Error(codes.AlreadyExists, "a topic with that key exists")
		}
		return nil, s.internal(ctx, "create topic", err)
	}
	p, err := s.topicWithReach(ctx, t)
	if err != nil {
		return nil, err
	}
	return &emailv1.CreateTopicResponse{Topic: p}, nil
}

func (s *marketingAdminService) UpdateTopic(ctx context.Context, req *emailv1.UpdateTopicRequest) (*emailv1.UpdateTopicResponse, error) {
	t, err := s.d.Topics.Get(ctx, req.GetKey())
	if err != nil {
		return nil, s.notFoundOr(ctx, "get topic", err, "topic not found")
	}
	t.Name, t.Description, t.Position = strings.TrimSpace(req.GetName()), strings.TrimSpace(req.GetDescription()), int(req.GetPosition())
	if t.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if err := s.d.Topics.Update(ctx, t); err != nil {
		return nil, s.notFoundOr(ctx, "update topic", err, "topic not found")
	}
	p, err := s.topicWithReach(ctx, t)
	if err != nil {
		return nil, err
	}
	return &emailv1.UpdateTopicResponse{Topic: p}, nil
}

func (s *marketingAdminService) ArchiveTopic(ctx context.Context, req *emailv1.ArchiveTopicRequest) (*emailv1.ArchiveTopicResponse, error) {
	if err := s.d.Topics.Archive(ctx, req.GetKey(), time.Now().UTC()); err != nil {
		return nil, s.notFoundOr(ctx, "archive topic", err, "topic not found")
	}
	t, err := s.d.Topics.Get(ctx, req.GetKey())
	if err != nil {
		return nil, s.internal(ctx, "reload topic", err)
	}
	return &emailv1.ArchiveTopicResponse{Topic: topicProto(t, 0)}, nil
}

// --- Suppressions ------------------------------------------------------------

func (s *marketingAdminService) ListSuppressions(ctx context.Context, req *emailv1.ListSuppressionsRequest) (*emailv1.ListSuppressionsResponse, error) {
	pageSize := int(req.GetPageSize())
	if pageSize <= 0 {
		pageSize = defaultContactPageSize
	}
	pageSize = min(pageSize, maxContactPageSize)
	scope := models.EmailSuppressionScope(req.GetScope())
	if scope != "" && scope != models.EmailSuppressionScopeMarketing && scope != models.EmailSuppressionScopeAll {
		return nil, status.Error(codes.InvalidArgument, "scope is marketing or all")
	}
	cursorAt, cursorID, err := decodeEmailCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	rows, err := s.d.Suppressions.List(ctx, repository.SuppressionFilter{
		Query: req.GetQuery(), Scope: scope, Limit: pageSize + 1, CursorCreatedAt: cursorAt, CursorID: cursorID,
	})
	if err != nil {
		return nil, s.internal(ctx, "list suppressions", err)
	}
	var next string
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		next = encodeEmailCursor(rows[pageSize-1].CreatedAt, rows[pageSize-1].ID)
	}
	out := &emailv1.ListSuppressionsResponse{NextPageToken: next}
	for i := range rows {
		out.Suppressions = append(out.Suppressions, suppressionProto(&rows[i]))
	}
	return out, nil
}

func (s *marketingAdminService) DeleteSuppression(ctx context.Context, req *emailv1.DeleteSuppressionRequest) (*emailv1.DeleteSuppressionResponse, error) {
	if err := s.d.Suppressions.Delete(ctx, req.GetId()); err != nil {
		return nil, s.notFoundOr(ctx, "delete suppression", err, "suppression not found")
	}
	slog.InfoContext(ctx, "suppression deleted", logging.AttrComponent, "grpcserver", "id", req.GetId(), "actor", req.GetActorEmail())
	return &emailv1.DeleteSuppressionResponse{}, nil
}

// --- Audiences ---------------------------------------------------------------

func (s *marketingAdminService) ListAudiences(ctx context.Context, req *emailv1.ListAudiencesRequest) (*emailv1.ListAudiencesResponse, error) {
	kind := models.EmailAudienceKind(req.GetKind())
	if kind != "" && kind != models.AudienceList && kind != models.AudienceSegment {
		return nil, status.Error(codes.InvalidArgument, "kind is list or segment")
	}
	rows, err := s.d.Audiences.List(ctx, kind)
	if err != nil {
		return nil, s.internal(ctx, "list audiences", err)
	}
	out := &emailv1.ListAudiencesResponse{}
	for i := range rows {
		p, err := s.audienceWithCount(ctx, &rows[i])
		if err != nil {
			return nil, err
		}
		out.Audiences = append(out.Audiences, p)
	}
	return out, nil
}

func (s *marketingAdminService) GetAudience(ctx context.Context, req *emailv1.GetAudienceRequest) (*emailv1.GetAudienceResponse, error) {
	a, err := s.d.Audiences.Get(ctx, req.GetId())
	if err != nil {
		return nil, s.notFoundOr(ctx, "get audience", err, "audience not found")
	}
	p, err := s.audienceWithCount(ctx, a)
	if err != nil {
		return nil, err
	}
	return &emailv1.GetAudienceResponse{Audience: p}, nil
}

func (s *marketingAdminService) CreateAudience(ctx context.Context, req *emailv1.CreateAudienceRequest) (*emailv1.CreateAudienceResponse, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, s.internal(ctx, "create audience", err)
	}
	a := &models.EmailAudience{ID: id, Name: strings.TrimSpace(req.GetName()), Kind: models.EmailAudienceKind(req.GetKind()), GroupID: req.GetGroupId(), CreatedBy: req.GetActorEmail()}
	if a.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	switch a.Kind {
	case models.AudienceList:
		if req.GetRules() != nil {
			return nil, status.Error(codes.InvalidArgument, "a list has no rules")
		}
		if a.GroupID != "" {
			if _, err := s.d.Groups.GetByID(ctx, a.GroupID); err != nil {
				return nil, s.notFoundOr(ctx, "get group", err, "group not found")
			}
		}
	case models.AudienceSegment:
		if a.GroupID != "" {
			return nil, status.Error(codes.InvalidArgument, "a segment can't sync from a group")
		}
		if a.Rules, err = rulesModel(req.GetRules()); err != nil {
			return nil, err
		}
	default:
		return nil, status.Error(codes.InvalidArgument, "kind is list or segment")
	}
	if err := s.d.Audiences.Create(ctx, nil, a); err != nil {
		return nil, s.internal(ctx, "create audience", err)
	}
	p, err := s.audienceWithCount(ctx, a)
	if err != nil {
		return nil, err
	}
	return &emailv1.CreateAudienceResponse{Audience: p}, nil
}

func (s *marketingAdminService) UpdateAudience(ctx context.Context, req *emailv1.UpdateAudienceRequest) (*emailv1.UpdateAudienceResponse, error) {
	a, err := s.d.Audiences.Get(ctx, req.GetId())
	if err != nil {
		return nil, s.notFoundOr(ctx, "get audience", err, "audience not found")
	}
	if a.Name = strings.TrimSpace(req.GetName()); a.Name == "" {
		return nil, status.Error(codes.InvalidArgument, "name is required")
	}
	if a.Kind == models.AudienceSegment {
		if a.Rules, err = rulesModel(req.GetRules()); err != nil {
			return nil, err
		}
	} else if req.GetRules() != nil {
		return nil, status.Error(codes.InvalidArgument, "a list has no rules")
	}
	if err := s.d.Audiences.Update(ctx, a); err != nil {
		return nil, s.notFoundOr(ctx, "update audience", err, "audience not found")
	}
	p, err := s.audienceWithCount(ctx, a)
	if err != nil {
		return nil, err
	}
	return &emailv1.UpdateAudienceResponse{Audience: p}, nil
}

func (s *marketingAdminService) DeleteAudience(ctx context.Context, req *emailv1.DeleteAudienceRequest) (*emailv1.DeleteAudienceResponse, error) {
	if err := s.d.Audiences.Delete(ctx, req.GetId()); err != nil {
		return nil, s.notFoundOr(ctx, "delete audience", err, "audience not found")
	}
	slog.InfoContext(ctx, "audience deleted", logging.AttrComponent, "grpcserver", "id", req.GetId(), "actor", req.GetActorEmail())
	return &emailv1.DeleteAudienceResponse{}, nil
}

func (s *marketingAdminService) PreviewAudience(ctx context.Context, req *emailv1.PreviewAudienceRequest) (*emailv1.PreviewAudienceResponse, error) {
	var q repository.ContactQuery
	switch {
	case req.GetAudienceId() != "":
		q.AudienceID = req.GetAudienceId()
	case req.GetRules() != nil:
		rules, err := rulesModel(req.GetRules())
		if err != nil {
			return nil, err
		}
		q.Rules = rules
	default:
		return nil, status.Error(codes.InvalidArgument, "rules or audience_id is required")
	}
	counts, err := s.d.Contacts.Count(ctx, q)
	if err != nil {
		return nil, s.queryErr(ctx, "preview audience", err)
	}
	q.Limit = previewSample
	rows, err := s.d.Contacts.List(ctx, q)
	if err != nil {
		return nil, s.queryErr(ctx, "preview audience", err)
	}
	sample, err := s.contactProtos(ctx, rows)
	if err != nil {
		return nil, s.internal(ctx, "preview audience", err)
	}
	topics, err := s.reachProtos(ctx, counts.Reach)
	if err != nil {
		return nil, s.internal(ctx, "preview audience", err)
	}
	return &emailv1.PreviewAudienceResponse{Count: int32(counts.Total), WorkspaceCount: int32(counts.Workspaces), Sample: sample, Topics: topics}, nil
}

func (s *marketingAdminService) audienceWithCount(ctx context.Context, a *models.EmailAudience) (*emailv1.Audience, error) {
	total, err := s.d.Contacts.Total(ctx, repository.ContactQuery{AudienceID: a.ID})
	if err != nil {
		return nil, s.queryErr(ctx, "count audience", err)
	}
	return audienceProto(a, total), nil
}

// --- Import ------------------------------------------------------------------

func (s *marketingAdminService) PrepareImport(_ context.Context, req *emailv1.PrepareImportRequest) (*emailv1.PrepareImportResponse, error) {
	p, err := s.d.Importer.Prepare(req.GetCsv())
	if err != nil {
		return nil, importErr(err)
	}
	out := &emailv1.PrepareImportResponse{
		Headers: p.Headers, RowCount: int32(p.RowCount),
		SuggestedMapping: &emailv1.ImportMapping{EmailColumn: int32(p.Suggested.Email), NameColumn: int32(p.Suggested.Name)},
	}
	for _, row := range p.Sample {
		out.Sample = append(out.Sample, &emailv1.ImportRow{Cells: row})
	}
	return out, nil
}

func (s *marketingAdminService) ReviewImport(ctx context.Context, req *emailv1.ReviewImportRequest) (*emailv1.ReviewImportResponse, error) {
	r, err := s.d.Importer.Review(ctx, req.GetCsv(), mappingModel(req.GetMapping()))
	if err != nil {
		return nil, s.importErr(ctx, err)
	}
	out := &emailv1.ReviewImportResponse{NewCount: int32(r.New), ExistingCount: int32(r.Existing), SuppressedCount: int32(r.Suppressed), InvalidCount: int32(r.Invalid)}
	for _, p := range r.Problems {
		out.Problems = append(out.Problems, &emailv1.ImportProblem{Row: int32(p.Row), Value: p.Value, Reason: p.Reason})
	}
	return out, nil
}

func (s *marketingAdminService) CommitImport(ctx context.Context, req *emailv1.CommitImportRequest) (*emailv1.CommitImportResponse, error) {
	done, err := s.d.Importer.Commit(ctx, marketing.Commit{
		CSV: req.GetCsv(), Mapping: mappingModel(req.GetMapping()),
		ConsentMethod: req.GetConsent().GetMethod(), ConsentStatement: req.GetConsent().GetStatement(),
		Topics: req.GetTopics(), ListID: req.GetListId(), NewListName: req.GetNewListName(),
		SkipConfirmation: req.GetSkipConfirmation(), Actor: req.GetActorEmail(),
	})
	if err != nil {
		return nil, s.importErr(ctx, err)
	}
	slog.InfoContext(ctx, "contacts imported", logging.AttrComponent, "grpcserver", "created", done.Created, "existing", done.Existing, "actor", req.GetActorEmail())
	return &emailv1.CommitImportResponse{
		Created: int32(done.Created), Existing: int32(done.Existing), Suppressed: int32(done.Suppressed),
		Invalid: int32(done.Invalid), ConfirmationsSent: int32(done.ConfirmationsSent), ListId: done.ListID,
	}, nil
}

// importErr maps the import's refusals; anything else is internal.
func (s *marketingAdminService) importErr(ctx context.Context, err error) error {
	if st := importErr(err); st != nil {
		return st
	}
	return s.notFoundOr(ctx, "import", err, "list not found")
}

func importErr(err error) error {
	switch {
	case errors.Is(err, marketing.ErrImportList), errors.Is(err, marketing.ErrImportConfirm):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, marketing.ErrImportTooLarge), errors.Is(err, marketing.ErrImportCSV), errors.Is(err, marketing.ErrImportMapping),
		errors.Is(err, marketing.ErrImportConsent), errors.Is(err, marketing.ErrUnknownTopic):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// --- Mapping -----------------------------------------------------------------

func contactQuery(conds []*emailv1.Condition, query, audienceID string) repository.ContactQuery {
	return repository.ContactQuery{Conditions: conditionModels(conds), Query: query, AudienceID: strings.TrimSpace(audienceID)}
}

func conditionModels(in []*emailv1.Condition) []models.AudienceCondition {
	out := make([]models.AudienceCondition, 0, len(in))
	for _, c := range in {
		out = append(out, models.AudienceCondition{Field: c.GetField(), Op: c.GetOp(), Values: c.GetValues()})
	}
	return out
}

// rulesModel converts and validates segment rules.
func rulesModel(in *emailv1.Rules) (*models.AudienceRules, error) {
	if in == nil {
		return nil, status.Error(codes.InvalidArgument, "a segment needs rules")
	}
	r := &models.AudienceRules{Match: in.GetMatch(), Conditions: conditionModels(in.GetConditions())}
	if r.Match == "" {
		r.Match = "all"
	}
	if err := repository.ValidateRules(r); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return r, nil
}

func mappingModel(m *emailv1.ImportMapping) marketing.Mapping {
	if m == nil {
		return marketing.Mapping{Email: -1, Name: -1}
	}
	return marketing.Mapping{Email: int(m.GetEmailColumn()), Name: int(m.GetNameColumn())}
}

// contact reads one contact as GetContact returns it.
func (s *marketingAdminService) contact(ctx context.Context, id string) (*emailv1.Contact, error) {
	row, err := s.d.Contacts.GetRow(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, s.notFoundOr(ctx, "get contact", err, "contact not found")
	}
	out, err := s.contactProtos(ctx, []repository.ContactRow{*row})
	if err != nil {
		return nil, s.internal(ctx, "get contact", err)
	}
	return out[0], nil
}

func (s *marketingAdminService) contactModel(ctx context.Context, id string) (*models.EmailContact, error) {
	c, err := s.d.Contacts.GetByID(ctx, strings.TrimSpace(id))
	if err != nil {
		return nil, s.notFoundOr(ctx, "get contact", err, "contact not found")
	}
	return c, nil
}

// contactProtos converts rows with their topics and workspaces.
func (s *marketingAdminService) contactProtos(ctx context.Context, rows []repository.ContactRow) ([]*emailv1.Contact, error) {
	topics, err := s.d.Topics.List(ctx, false)
	if err != nil {
		return nil, err
	}
	accountIDs := make([]string, 0, len(rows))
	for _, r := range rows {
		if r.AccountID != "" {
			accountIDs = append(accountIDs, r.AccountID)
		}
	}
	workspaces, err := s.d.Contacts.Workspaces(ctx, accountIDs)
	if err != nil {
		return nil, err
	}
	out := make([]*emailv1.Contact, 0, len(rows))
	for i := range rows {
		out = append(out, contactProto(&rows[i], topics, workspaces[rows[i].AccountID]))
	}
	return out, nil
}

func contactProto(r *repository.ContactRow, topics []models.EmailTopic, workspaces []repository.ContactWorkspace) *emailv1.Contact {
	c := &emailv1.Contact{
		Id: r.ID, Email: r.Email, Name: r.Name, AccountId: r.AccountID, Source: string(r.Source), Status: r.Status,
		ConfirmedAt: optionalTime(r.ConfirmedAt), CreatedAt: timestamppb.New(r.CreatedAt),
		LastActiveAt: optionalTime(r.LastActiveAt), LastOpenedAt: optionalTime(r.LastOpenedAt),
	}
	if r.Consent != nil {
		c.Consent = &emailv1.Consent{Method: r.Consent.Method, Statement: r.Consent.Statement, At: timestamppb.New(r.Consent.At), By: r.Consent.By}
	}
	for i := range topics {
		t := &topics[i]
		ch := r.Choice(t.Key)
		ct := &emailv1.ContactTopic{Key: t.Key, Subscribed: r.Subscribed(t), Source: string(ch.Source), ChangedBy: ch.By}
		if !ch.At.IsZero() {
			ct.ChangedAt = timestamppb.New(ch.At)
		}
		c.Topics = append(c.Topics, ct)
	}
	for _, w := range workspaces {
		c.Workspaces = append(c.Workspaces, &emailv1.ContactWorkspace{
			TenantId: w.TenantID, TenantName: w.TenantName, UserId: w.UserID, Role: w.Role,
			TierId: w.TierID, TierName: w.TierName, WorkspaceStatus: w.WorkspaceStatus,
			WeeklyReport: w.Role == models.RoleOwner && !w.WeeklyOptOut,
		})
	}
	return c
}

// reachProtos lists reach per active topic, in topic order.
func (s *marketingAdminService) reachProtos(ctx context.Context, reach map[string]int) ([]*emailv1.TopicReach, error) {
	topics, err := s.d.Topics.List(ctx, false)
	if err != nil {
		return nil, err
	}
	out := make([]*emailv1.TopicReach, 0, len(topics))
	for _, t := range topics {
		out = append(out, &emailv1.TopicReach{Key: t.Key, Reach: int32(reach[t.Key])})
	}
	return out, nil
}

func topicProto(t *models.EmailTopic, reach int) *emailv1.Topic {
	return &emailv1.Topic{
		Key: t.Key, Name: t.Name, Description: t.Description, SubscribeNew: t.SubscribeNew, Position: int32(t.Position),
		CreatedAt: timestamppb.New(t.CreatedAt), ArchivedAt: optionalTime(t.ArchivedAt), Reach: int32(reach),
	}
}

func audienceProto(a *models.EmailAudience, members int) *emailv1.Audience {
	p := &emailv1.Audience{
		Id: a.ID, Name: a.Name, Kind: string(a.Kind), GroupId: a.GroupID, CreatedBy: a.CreatedBy,
		CreatedAt: timestamppb.New(a.CreatedAt), UpdatedAt: timestamppb.New(a.UpdatedAt), MemberCount: int32(members),
	}
	if a.Rules != nil {
		p.Rules = &emailv1.Rules{Match: a.Rules.Match}
		for _, c := range a.Rules.Conditions {
			p.Rules.Conditions = append(p.Rules.Conditions, &emailv1.Condition{Field: c.Field, Op: c.Op, Values: c.Values})
		}
	}
	return p
}

func suppressionProto(s *models.EmailSuppression) *emailv1.Suppression {
	return &emailv1.Suppression{
		Id: s.ID, Email: s.Email, Scope: string(s.Scope), Reason: string(s.Reason), Source: string(s.Source),
		CreatedAt: timestamppb.New(s.CreatedAt),
	}
}

// --- Errors ------------------------------------------------------------------

// queryErr maps a contact query's failures: bad conditions, an unknown
// audience, or internal.
func (s *marketingAdminService) queryErr(ctx context.Context, op string, err error) error {
	if errors.Is(err, repository.ErrInvalidCondition) {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return s.notFoundOr(ctx, op, err, "audience not found")
}

func (s *marketingAdminService) notFoundOr(ctx context.Context, op string, err error, msg string) error {
	if errors.Is(err, sql.ErrNoRows) {
		return status.Error(codes.NotFound, msg)
	}
	return s.internal(ctx, op, err)
}

func (s *marketingAdminService) internal(ctx context.Context, op string, err error) error {
	slog.ErrorContext(ctx, "marketing admin "+op, logging.AttrComponent, "grpcserver", logging.AttrError, err)
	return status.Error(codes.Internal, op+" failed")
}
