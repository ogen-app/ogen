package server

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	feedbackv1 "github.com/ogen-app/ogen/gen/feedback/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

const (
	defaultFeedbackPageSize = 50
	maxFeedbackPageSize     = 100
	// feedbackURLTTL is how long an attachment URL Harbor shows stays valid.
	feedbackURLTTL = 5 * time.Minute
)

// FeedbackAdmin is what FeedbackAdminService reads and writes with. Storage
// signs attachment URLs; with PublicRead the plain public URL is used.
type FeedbackAdmin struct {
	Repo       repository.FeedbackAdminRepository
	Storage    storage.Storage
	PublicRead bool
	// Admin is the write side; nil leaves the writes Unimplemented.
	Admin *feedback.Admin
}

// feedbackAdminService serves Harbor's feedback inbox across every
// workspace.
type feedbackAdminService struct {
	feedbackv1.UnimplementedFeedbackAdminServiceServer
	FeedbackAdmin
}

// registerFeedbackAdmin wires FeedbackAdminService when its repository is
// set; without it every call is Unimplemented.
func registerFeedbackAdmin(srv *grpc.Server, d FeedbackAdmin) {
	if d.Repo == nil {
		return
	}
	feedbackv1.RegisterFeedbackAdminServiceServer(srv, &feedbackAdminService{FeedbackAdmin: d})
}

func (s *feedbackAdminService) internal(ctx context.Context, op string, err error) error {
	slog.ErrorContext(ctx, "feedback admin "+op, logging.AttrComponent, "grpcserver", logging.AttrError, err)
	return status.Error(codes.Internal, op+" failed")
}

func (s *feedbackAdminService) ListFeedback(ctx context.Context, req *feedbackv1.ListFeedbackRequest) (*feedbackv1.ListFeedbackResponse, error) {
	f, err := feedbackFilter(req.GetFilter())
	if err != nil {
		return nil, err
	}
	sort := repository.FeedbackSort(cmp.Or(req.GetSort(), string(repository.FeedbackSortReceivedAsc)))
	if !sort.Valid() {
		return nil, status.Error(codes.InvalidArgument, "sort must be received_asc, received_desc or updated_desc")
	}
	size := int(req.GetPageSize())
	switch {
	case size == 0:
		size = defaultFeedbackPageSize
	case size < 0 || size > maxFeedbackPageSize:
		return nil, status.Error(codes.InvalidArgument, "page_size must be 1 to 100")
	}
	at, id, err := decodeFeedbackPageToken(req.GetPageToken(), sort)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	rows, err := s.Repo.List(ctx, repository.FeedbackAdminPage{Filter: f, Sort: sort, Limit: size + 1, CursorAt: at, CursorID: id})
	if err != nil {
		return nil, s.internal(ctx, "list feedback", err)
	}
	resp := &feedbackv1.ListFeedbackResponse{}
	if len(rows) > size {
		rows = rows[:size]
		last := rows[size-1]
		resp.NextPageToken = encodeFeedbackPageToken(sort, last.Feedback)
	}
	for i := range rows {
		resp.Items = append(resp.Items, feedbackSummary(&rows[i]))
	}
	return resp, nil
}

func (s *feedbackAdminService) CountByStatus(ctx context.Context, req *feedbackv1.CountByStatusRequest) (*feedbackv1.CountByStatusResponse, error) {
	f, err := feedbackFilter(req.GetFilter())
	if err != nil {
		return nil, err
	}
	counts, err := s.Repo.CountByStatus(ctx, f)
	if err != nil {
		return nil, s.internal(ctx, "count feedback", err)
	}
	resp := &feedbackv1.CountByStatusResponse{Counts: map[string]int32{}}
	for st, n := range counts {
		resp.Counts[st] = int32(n)
		resp.Total += int32(n)
	}
	return resp, nil
}

func (s *feedbackAdminService) GetFeedback(ctx context.Context, req *feedbackv1.GetFeedbackRequest) (*feedbackv1.GetFeedbackResponse, error) {
	if req.GetId() == "" && req.GetNumber() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "id or number is required")
	}
	row, err := s.Repo.Get(ctx, req.GetId(), req.GetNumber())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "feedback not found")
	}
	if err != nil {
		return nil, s.internal(ctx, "get feedback", err)
	}
	full, err := s.fullFeedback(ctx, row)
	if err != nil {
		return nil, s.internal(ctx, "get feedback", err)
	}
	resp := &feedbackv1.GetFeedbackResponse{Feedback: full}
	if resp.Timeline, err = s.timeline(ctx, row.ID); err != nil {
		return nil, s.internal(ctx, "feedback timeline", err)
	}
	dups, err := s.Repo.Duplicates(ctx, row.ID)
	if err != nil {
		return nil, s.internal(ctx, "feedback duplicates", err)
	}
	for i := range dups {
		resp.Duplicates = append(resp.Duplicates, feedbackSummary(&dups[i]))
	}
	if row.MergedIntoID != nil {
		root, err := s.Repo.Get(ctx, *row.MergedIntoID, 0)
		switch {
		case err == nil:
			resp.DuplicateOf = feedbackSummary(root)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, s.internal(ctx, "feedback original", err)
		}
	}
	total, open, err := s.Repo.ReporterCounts(ctx, row.AccountID, row.TenantID)
	if err != nil {
		return nil, s.internal(ctx, "feedback reporter", err)
	}
	resp.Reporter = &feedbackv1.Reporter{
		Tester:        feedbackTester(row),
		Workspace:     feedbackWorkspace(row),
		FeedbackCount: int32(total),
		OpenCount:     int32(open),
	}
	return resp, nil
}

func (s *feedbackAdminService) GetAttachmentURL(ctx context.Context, req *feedbackv1.GetAttachmentURLRequest) (*feedbackv1.GetAttachmentURLResponse, error) {
	a, err := s.Repo.Attachment(ctx, req.GetAttachmentId())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, status.Error(codes.NotFound, "attachment not found")
	}
	if err != nil {
		return nil, s.internal(ctx, "get attachment", err)
	}
	if a.PurgedAt != nil {
		return nil, status.Error(codes.FailedPrecondition, "the attachment was deleted after its retention period")
	}
	url, err := s.attachmentURL(ctx, a.S3Key)
	if err != nil {
		return nil, s.internal(ctx, "sign attachment url", err)
	}
	resp := &feedbackv1.GetAttachmentURLResponse{Url: url}
	// A public URL doesn't expire.
	if !s.PublicRead {
		resp.ExpiresAt = timestamppb.New(time.Now().Add(feedbackURLTTL))
	}
	return resp, nil
}

// attachmentURL signs a 5-minute GET for key, or returns its public URL.
func (s *feedbackAdminService) attachmentURL(ctx context.Context, key string) (string, error) {
	if s.Storage == nil {
		return "", errors.New("storage not configured")
	}
	if s.PublicRead {
		return s.Storage.PublicURL(key), nil
	}
	return s.Storage.PresignedGetURL(ctx, key, feedbackURLTTL)
}

// fullFeedback is the item in full, with signed attachment URLs.
func (s *feedbackAdminService) fullFeedback(ctx context.Context, row *repository.FeedbackAdminRow) (*feedbackv1.Feedback, error) {
	f := &row.Feedback
	out := &feedbackv1.Feedback{
		Summary:            feedbackSummary(row),
		Message:            f.Message,
		PromptKey:          deref(f.PromptKey),
		AssistantMessageId: deref(f.AssistantMessageID),
		TesterSeenAt:       optionalTime(f.TesterSeenAt),
		FirstReplyAt:       optionalTime(f.FirstReplyAt),
	}
	var err error
	if out.Details, err = structpb.NewStruct(f.Details); err != nil {
		return nil, err
	}
	if out.Context, err = structpb.NewStruct(f.Context); err != nil {
		return nil, err
	}
	atts, err := s.Repo.Attachments(ctx, f.ID)
	if err != nil {
		return nil, err
	}
	for _, a := range atts {
		pa := &feedbackv1.Attachment{
			Id: a.ID, Kind: string(a.Kind), Name: a.Name, MimeType: a.MimeType, SizeBytes: a.SizeBytes,
			Purged: a.PurgedAt != nil, CreatedAt: timestamppb.New(a.CreatedAt), PurgedAt: optionalTime(a.PurgedAt),
		}
		if !pa.Purged {
			// A URL that can't be signed is left out: the page still renders.
			if url, err := s.attachmentURL(ctx, a.S3Key); err == nil {
				pa.Url = url
			} else {
				slog.WarnContext(ctx, "feedback admin: attachment url", logging.AttrComponent, "grpcserver",
					"attachment_id", a.ID, logging.AttrError, err)
			}
		}
		out.Attachments = append(out.Attachments, pa)
	}
	return out, nil
}

// timeline is every message and event, oldest first.
func (s *feedbackAdminService) timeline(ctx context.Context, id string) ([]*feedbackv1.TimelineEntry, error) {
	t, err := s.Repo.Timeline(ctx, id)
	if err != nil {
		return nil, err
	}
	type entry struct {
		at time.Time
		e  *feedbackv1.TimelineEntry
	}
	entries := make([]entry, 0, len(t.Messages)+len(t.Events))
	// Events go first, so a change and the reply written with it (same
	// time) read as the change, then the reply that explains it.
	for i := range t.Events {
		ev, err := feedbackEvent(&t.Events[i])
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{t.Events[i].CreatedAt, &feedbackv1.TimelineEntry{Entry: &feedbackv1.TimelineEntry_Event{Event: ev}}})
	}
	for i := range t.Messages {
		m := &t.Messages[i]
		entries = append(entries, entry{m.CreatedAt, &feedbackv1.TimelineEntry{Entry: &feedbackv1.TimelineEntry_Message{Message: feedbackMessage(m)}}})
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return a.at.Compare(b.at) })
	out := make([]*feedbackv1.TimelineEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.e)
	}
	return out, nil
}

func feedbackMessage(m *models.FeedbackMessage) *feedbackv1.Message {
	return &feedbackv1.Message{
		Id: m.ID, FeedbackId: m.FeedbackID, Body: m.Body, Internal: m.Internal,
		AuthorEmail: m.Author, AuthorName: m.AuthorName, AuthorLabel: m.AuthorLabel,
		CreatedAt: timestamppb.New(m.CreatedAt), EditedAt: optionalTime(m.EditedAt),
	}
}

func feedbackEvent(e *models.FeedbackEvent) (*feedbackv1.Event, error) {
	details, err := structpb.NewStruct(e.Payload)
	if err != nil {
		return nil, err
	}
	return &feedbackv1.Event{
		Id: e.ID, Kind: e.Kind, FromStatus: string(e.FromStatus), ToStatus: string(e.ToStatus), Reason: e.Reason,
		Actor:     &feedbackv1.Actor{Kind: e.ActorKind, Email: e.Actor, Name: e.ActorName},
		Details:   details,
		CreatedAt: timestamppb.New(e.CreatedAt),
	}, nil
}

func feedbackSummary(row *repository.FeedbackAdminRow) *feedbackv1.FeedbackSummary {
	f := &row.Feedback
	s := &feedbackv1.FeedbackSummary{
		Id: f.ID, Number: f.Number, DisplayId: f.DisplayID(), Type: string(f.Type), Source: string(f.Source),
		Title: feedback.Title(f.Message), Status: string(f.Status), HasAttachments: row.HasAttachments,
		Tester: feedbackTester(row), Workspace: feedbackWorkspace(row),
		AssigneeEmail: deref(f.AssigneeEmail), Tags: row.Tags, MergedIntoId: deref(f.MergedIntoID),
		CreatedAt: timestamppb.New(f.CreatedAt), UpdatedAt: timestamppb.New(f.UpdatedAt), ClosedAt: optionalTime(f.ClosedAt),
	}
	if f.Rating != nil {
		s.Rating = int32(*f.Rating)
	}
	for _, l := range row.IssueLinks {
		s.IssueLinks = append(s.IssueLinks, &feedbackv1.IssueLink{
			Provider: l.Provider, IssueId: l.IssueID, Key: l.Key, Url: l.URL, Title: l.Title,
			StateType: l.StateType, StateName: l.StateName, SyncedAt: timestamppb.New(l.SyncedAt),
		})
	}
	return s
}

// feedbackTester is who sent the item: their current membership, or the name
// and email kept on the item once they are no longer a member.
func feedbackTester(row *repository.FeedbackAdminRow) *feedbackv1.Tester {
	t := &feedbackv1.Tester{AccountId: row.AccountID, Name: row.AuthorName, Email: row.AuthorEmail}
	if row.MemberID == nil {
		t.Removed = true
		return t
	}
	t.UserId = *row.MemberID
	t.Name = cmp.Or(deref(row.MemberName), t.Name)
	t.Email = cmp.Or(deref(row.MemberEmail), t.Email)
	t.Role = deref(row.MemberRole)
	return t
}

func feedbackWorkspace(row *repository.FeedbackAdminRow) *feedbackv1.Workspace {
	w := &feedbackv1.Workspace{
		TenantId: row.TenantID, Name: row.TenantName, Slug: row.TenantSlug, TierId: row.TierID, TierName: row.TierName,
	}
	for _, g := range row.Groups {
		w.Groups = append(w.Groups, &feedbackv1.Group{Id: g.ID, Name: g.Name})
	}
	return w
}

// feedbackFilter validates and converts the request's filter.
func feedbackFilter(in *feedbackv1.FeedbackFilter) (repository.FeedbackAdminFilter, error) {
	f := repository.FeedbackAdminFilter{
		Statuses: in.GetStatuses(), Types: in.GetTypes(), Sources: in.GetSources(),
		TenantID: in.GetTenantId(), TierIDs: in.GetTierIds(), GroupIDs: in.GetGroupIds(),
		Assignee: strings.TrimSpace(in.GetAssignee()), IssueKey: in.GetIssueKey(), IssueStateTypes: in.GetIssueStateTypes(),
		RatingMin: int(in.GetRatingMin()), RatingMax: int(in.GetRatingMax()),
		Query: in.GetQuery(), Tags: in.GetTags(),
	}
	// Optional bools are read off the message itself, which a request without
	// a filter leaves nil.
	if in != nil && in.HasIssue != nil {
		f.HasIssue = new(in.GetHasIssue())
	}
	if in != nil && in.HasAttachments != nil {
		f.HasAttachments = new(in.GetHasAttachments())
	}
	if in.GetCreatedFrom() != nil {
		f.CreatedFrom = in.GetCreatedFrom().AsTime()
	}
	if in.GetCreatedTo() != nil {
		f.CreatedTo = in.GetCreatedTo().AsTime()
	}
	for _, st := range f.Statuses {
		if !models.FeedbackStatus(st).Valid() {
			return f, status.Errorf(codes.InvalidArgument, "unknown status %q", st)
		}
	}
	for _, t := range f.Types {
		if !models.FeedbackType(t).Valid() {
			return f, status.Errorf(codes.InvalidArgument, "unknown type %q", t)
		}
	}
	for _, src := range f.Sources {
		if !models.FeedbackSource(src).Valid() {
			return f, status.Errorf(codes.InvalidArgument, "unknown source %q", src)
		}
	}
	if f.RatingMin < 0 || f.RatingMin > 5 || f.RatingMax < 0 || f.RatingMax > 5 {
		return f, status.Error(codes.InvalidArgument, "rating bounds must be 1 to 5")
	}
	return f, nil
}

// encodeFeedbackPageToken is base64url("<sort>|<unix nanos>|<id>") of the
// page's last row, by created_at or, sorted by update, updated_at.
func encodeFeedbackPageToken(sort repository.FeedbackSort, f models.Feedback) string {
	at := f.CreatedAt
	if sort == repository.FeedbackSortUpdatedDesc {
		at = f.UpdatedAt
	}
	raw := string(sort) + "|" + strconv.FormatInt(at.UnixNano(), 10) + "|" + f.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// decodeFeedbackPageToken reads a token of sort; an empty token is the first
// page, and a token of another sort is invalid.
func decodeFeedbackPageToken(token string, sort repository.FeedbackSort) (time.Time, string, error) {
	if token == "" {
		return time.Time{}, "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return time.Time{}, "", err
	}
	parts := strings.SplitN(string(b), "|", 3)
	if len(parts) != 3 || parts[0] != string(sort) || parts[2] == "" {
		return time.Time{}, "", errors.New("malformed page token")
	}
	n, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return time.Time{}, "", err
	}
	return time.Unix(0, n).UTC(), parts[2], nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func optionalTime(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}
