package server

import (
	"context"
	"errors"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	emailv1 "github.com/ogen-app/ogen/gen/email/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/marketing"
)

// broadcastsWired answers Unimplemented when the broadcast half isn't wired.
func (s *marketingAdminService) broadcastsWired() error {
	if s.d.Broadcasts == nil || s.d.BroadcastRepo == nil || s.d.BroadcastReport == nil {
		return status.Error(codes.Unimplemented, "broadcasts are not wired")
	}
	return nil
}

func pageSize(n int32) int {
	if n <= 0 {
		return defaultContactPageSize
	}
	return min(int(n), maxContactPageSize)
}

// --- Broadcasts ----------------------------------------------------------------

func (s *marketingAdminService) ListBroadcasts(ctx context.Context, req *emailv1.ListBroadcastsRequest) (*emailv1.ListBroadcastsResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	size := pageSize(req.GetPageSize())
	at, id, err := decodeEmailCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	f := repository.BroadcastListFilter{Query: strings.TrimSpace(req.GetQuery()), Limit: size + 1, CursorCreatedAt: at, CursorID: id}
	for _, st := range req.GetStatus() {
		f.Statuses = append(f.Statuses, models.BroadcastStatus(st))
	}
	rows, err := s.d.BroadcastRepo.List(ctx, f)
	if err != nil {
		return nil, s.internal(ctx, "list broadcasts", err)
	}
	var next string
	if len(rows) > size {
		rows = rows[:size]
		next = encodeEmailCursor(rows[size-1].CreatedAt, rows[size-1].ID)
	}
	out, err := s.broadcastProtos(ctx, rows)
	if err != nil {
		return nil, s.internal(ctx, "list broadcasts", err)
	}
	return &emailv1.ListBroadcastsResponse{Broadcasts: out, NextPageToken: next}, nil
}

func (s *marketingAdminService) GetBroadcast(ctx context.Context, req *emailv1.GetBroadcastRequest) (*emailv1.GetBroadcastResponse, error) {
	b, err := s.broadcast(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	return &emailv1.GetBroadcastResponse{Broadcast: b}, nil
}

func (s *marketingAdminService) CreateBroadcast(ctx context.Context, req *emailv1.CreateBroadcastRequest) (*emailv1.CreateBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	b, err := s.d.Broadcasts.Create(ctx, marketing.BroadcastInput{
		Name: req.GetName(), Label: req.GetLabel(), Subject: req.GetSubject(), PreviewText: req.GetPreviewText(),
		FromName: req.GetFromName(), ReplyTo: req.GetReplyTo(), Topic: req.GetTopic(), AudienceID: req.GetAudienceId(),
		ContentJSON: req.GetContentJson(),
	}, req.GetActorEmail())
	if err != nil {
		return nil, s.broadcastErr(ctx, "create broadcast", err)
	}
	out, err := s.broadcast(ctx, b.ID)
	return &emailv1.CreateBroadcastResponse{Broadcast: out}, err
}

func (s *marketingAdminService) UpdateBroadcast(ctx context.Context, req *emailv1.UpdateBroadcastRequest) (*emailv1.UpdateBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	_, err := s.d.Broadcasts.Update(ctx, req.GetId(), marketing.BroadcastInput{
		Name: req.GetName(), Label: req.GetLabel(), Subject: req.GetSubject(), PreviewText: req.GetPreviewText(),
		FromName: req.GetFromName(), ReplyTo: req.GetReplyTo(), Topic: req.GetTopic(), AudienceID: req.GetAudienceId(),
		ContentJSON: req.GetContentJson(),
	}, req.GetActorEmail())
	if err != nil {
		return nil, s.broadcastErr(ctx, "update broadcast", err)
	}
	out, err := s.broadcast(ctx, req.GetId())
	return &emailv1.UpdateBroadcastResponse{Broadcast: out}, err
}

func (s *marketingAdminService) DeleteBroadcast(ctx context.Context, req *emailv1.DeleteBroadcastRequest) (*emailv1.DeleteBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	if err := s.d.Broadcasts.Delete(ctx, req.GetId()); err != nil {
		return nil, s.broadcastErr(ctx, "delete broadcast", err)
	}
	return &emailv1.DeleteBroadcastResponse{}, nil
}

func (s *marketingAdminService) RenderBroadcastPreview(ctx context.Context, req *emailv1.RenderBroadcastPreviewRequest) (*emailv1.RenderBroadcastPreviewResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	p, err := s.d.Broadcasts.Preview(ctx, marketing.PreviewInput{
		ID: req.GetId(), ContactID: req.GetContactId(),
		ContentJSON: req.ContentJson, Topic: req.Topic, PreviewText: req.PreviewText, Subject: req.Subject,
	})
	if err != nil {
		return nil, s.broadcastErr(ctx, "render broadcast preview", err)
	}
	return &emailv1.RenderBroadcastPreviewResponse{Subject: p.Subject, Html: p.HTML, Text: p.Text, SizeBytes: int32(p.Size)}, nil
}

func (s *marketingAdminService) ReviewBroadcast(ctx context.Context, req *emailv1.ReviewBroadcastRequest) (*emailv1.ReviewBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	r, err := s.d.Broadcasts.Review(ctx, req.GetId())
	if err != nil {
		return nil, s.broadcastErr(ctx, "review broadcast", err)
	}
	return &emailv1.ReviewBroadcastResponse{
		Checks: checkProtos(r.Checks),
		Reach: &emailv1.BroadcastReach{
			Total: int32(r.Reach.Total), Reachable: int32(r.Reach.Reachable), Suppressed: int32(r.Reach.Suppressed),
			Unconfirmed: int32(r.Reach.Unconfirmed), TopicOff: int32(r.Reach.TopicOff),
		},
		SizeBytes: int32(r.Size),
	}, nil
}

func (s *marketingAdminService) SendBroadcastTest(ctx context.Context, req *emailv1.SendBroadcastTestRequest) (*emailv1.SendBroadcastTestResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	n, err := s.d.Broadcasts.SendTest(ctx, req.GetId(), req.GetEmails(), req.GetContactId())
	if err != nil {
		return nil, s.broadcastErr(ctx, "send broadcast test", err)
	}
	return &emailv1.SendBroadcastTestResponse{Queued: int32(n)}, nil
}

func (s *marketingAdminService) ScheduleBroadcast(ctx context.Context, req *emailv1.ScheduleBroadcastRequest) (*emailv1.ScheduleBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	var at time.Time
	if req.GetSendAt() != nil {
		at = req.GetSendAt().AsTime()
	}
	_, checks, err := s.d.Broadcasts.Schedule(ctx, req.GetId(), at, req.GetActorEmail())
	if err != nil {
		return nil, s.broadcastErr(ctx, "schedule broadcast", err)
	}
	out, err := s.broadcast(ctx, req.GetId())
	return &emailv1.ScheduleBroadcastResponse{Broadcast: out, Checks: checkProtos(checks)}, err
}

func (s *marketingAdminService) CancelBroadcast(ctx context.Context, req *emailv1.CancelBroadcastRequest) (*emailv1.CancelBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	if _, err := s.d.Broadcasts.Cancel(ctx, req.GetId(), req.GetActorEmail()); err != nil {
		return nil, s.broadcastErr(ctx, "cancel broadcast", err)
	}
	out, err := s.broadcast(ctx, req.GetId())
	return &emailv1.CancelBroadcastResponse{Broadcast: out}, err
}

func (s *marketingAdminService) StopBroadcast(ctx context.Context, req *emailv1.StopBroadcastRequest) (*emailv1.StopBroadcastResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	if _, err := s.d.Broadcasts.Stop(ctx, req.GetId(), req.GetActorEmail()); err != nil {
		return nil, s.broadcastErr(ctx, "stop broadcast", err)
	}
	out, err := s.broadcast(ctx, req.GetId())
	return &emailv1.StopBroadcastResponse{Broadcast: out}, err
}

// --- Report and Sent log ----------------------------------------------------

func (s *marketingAdminService) GetBroadcastReport(ctx context.Context, req *emailv1.GetBroadcastReportRequest) (*emailv1.GetBroadcastReportResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	r, err := s.d.Broadcasts.Report(ctx, req.GetId())
	if err != nil {
		return nil, s.broadcastErr(ctx, "broadcast report", err)
	}
	b, err := s.broadcast(ctx, req.GetId())
	if err != nil {
		return nil, err
	}
	f := r.Funnel
	out := &emailv1.GetBroadcastReportResponse{
		Broadcast: b,
		Funnel:    funnelProto(f),
		Problems:  problemsProto(f),
		NotSent:   notSentProto(f, r.Broadcast.ReachAtSend),
	}
	for i, n := range r.Opens {
		out.Opens = append(out.Opens, &emailv1.OpenBucket{Start: timestamppb.New(r.OpensFrom.Add(time.Duration(i) * 2 * time.Hour)), Opens: int32(n)})
	}
	for _, l := range r.Links {
		out.Links = append(out.Links, &emailv1.LinkClicks{Url: l.URL, Label: l.Label, Clicks: int32(l.Clicks), Rate: rate(l.Clicks, f.Delivered)})
	}
	for _, t := range r.Tiers {
		out.Tiers = append(out.Tiers, &emailv1.TierRow{
			TierId: t.TierID, TierName: t.TierName, Sent: int32(t.Sent), Opened: int32(t.Opened),
			Clicked: int32(t.Clicked), Unsubscribed: int32(t.Unsubscribed),
		})
	}
	if p := r.Previous; p != nil {
		out.Previous = &emailv1.BroadcastComparison{
			BroadcastId: p.ID, Name: p.Name, StartedAt: tsOrNil(p.StartedAt),
			Funnel: funnelProto(r.PreviousFunnel), Problems: problemsProto(r.PreviousFunnel),
		}
	}
	return out, nil
}

func (s *marketingAdminService) ListBroadcastRecipients(ctx context.Context, req *emailv1.ListBroadcastRecipientsRequest) (*emailv1.ListBroadcastRecipientsResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.GetId()) == "" {
		return nil, status.Error(codes.InvalidArgument, "id is required")
	}
	rows, next, err := s.sentEmails(ctx, repository.SentEmailFilter{
		BroadcastID: req.GetId(), Statuses: logStatuses(req.GetStatus()), Recipient: strings.TrimSpace(req.GetQuery()),
	}, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	out := &emailv1.ListBroadcastRecipientsResponse{NextPageToken: next}
	for i := range rows {
		out.Recipients = append(out.Recipients, &emailv1.BroadcastRecipient{
			Email: emailSummaryProto(&rows[i].EmailLog), ContactId: rows[i].ContactID, ContactName: rows[i].ContactName,
		})
	}
	return out, nil
}

func (s *marketingAdminService) ListSentEmails(ctx context.Context, req *emailv1.ListSentEmailsRequest) (*emailv1.ListSentEmailsResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	switch req.GetSource() {
	case "", "broadcast":
	default:
		// Journeys send no email yet; no other source has any.
		return &emailv1.ListSentEmailsResponse{}, nil
	}
	f := repository.SentEmailFilter{
		BroadcastID: req.GetBroadcastId(), Topic: req.GetTopic(), Statuses: logStatuses(req.GetStatus()),
		Recipient: strings.TrimSpace(req.GetRecipient()),
	}
	if req.GetFrom() != nil {
		f.From = req.GetFrom().AsTime()
	}
	if req.GetTo() != nil {
		f.To = req.GetTo().AsTime()
	}
	rows, next, err := s.sentEmails(ctx, f, req.GetPageSize(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	out := &emailv1.ListSentEmailsResponse{NextPageToken: next}
	for i := range rows {
		r := &rows[i]
		out.Emails = append(out.Emails, &emailv1.SentEmail{
			Email: emailSummaryProto(&r.EmailLog), Source: "broadcast", BroadcastId: r.BroadcastID,
			BroadcastName: r.BroadcastName, Subject: r.Subject, ContactId: r.ContactID, ContactName: r.ContactName,
			WorkspaceName: r.WorkspaceName,
		})
	}
	return out, nil
}

// sentEmails pages the Sent log with f.
func (s *marketingAdminService) sentEmails(ctx context.Context, f repository.SentEmailFilter, size int32, token string) ([]repository.SentEmailRow, string, error) {
	n := pageSize(size)
	at, id, err := decodeEmailCursor(token)
	if err != nil {
		return nil, "", status.Error(codes.InvalidArgument, "invalid page_token")
	}
	f.Limit, f.CursorCreatedAt, f.CursorID = n+1, at, id
	rows, err := s.d.BroadcastReport.SentEmails(ctx, f)
	if err != nil {
		return nil, "", s.internal(ctx, "list sent emails", err)
	}
	var next string
	if len(rows) > n {
		rows = rows[:n]
		next = encodeEmailCursor(rows[n-1].CreatedAt, rows[n-1].ID)
	}
	return rows, next, nil
}

func (s *marketingAdminService) GetSentEmail(ctx context.Context, req *emailv1.GetSentEmailRequest) (*emailv1.GetSentEmailResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	if s.emails == nil {
		return nil, status.Error(codes.Unimplemented, "email detail is not wired")
	}
	log, err := s.d.BroadcastReport.SentEmail(ctx, req.GetEmailId())
	if err != nil {
		return nil, s.notFoundOr(ctx, "get sent email", err, "email not found")
	}
	detail, err := s.emails.detail(ctx, log)
	if err != nil {
		return nil, err
	}
	return &emailv1.GetSentEmailResponse{Email: detail}, nil
}

// --- Images, saved blocks and releases ----------------------------------------

func (s *marketingAdminService) UploadEmailImage(ctx context.Context, req *emailv1.UploadEmailImageRequest) (*emailv1.UploadEmailImageResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the image library is not wired")
	}
	im, err := s.d.Library.UploadImage(ctx, req.GetData(), req.GetAlt(), req.GetActorEmail())
	if errors.Is(err, marketing.ErrImageHostOff) {
		return nil, status.Error(codes.FailedPrecondition, "no public host for email images is configured (EMAIL_ASSETS_PUBLIC_URL)")
	}
	if err != nil {
		return nil, s.broadcastErr(ctx, "upload email image", err)
	}
	return &emailv1.UploadEmailImageResponse{Image: imageProto(im)}, nil
}

func (s *marketingAdminService) ListEmailImages(ctx context.Context, req *emailv1.ListEmailImagesRequest) (*emailv1.ListEmailImagesResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the image library is not wired")
	}
	n := pageSize(req.GetPageSize())
	at, id, err := decodeEmailCursor(req.GetPageToken())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, "invalid page_token")
	}
	rows, err := s.d.Library.ListImages(ctx, n+1, at, id)
	if err != nil {
		return nil, s.internal(ctx, "list email images", err)
	}
	out := &emailv1.ListEmailImagesResponse{}
	if len(rows) > n {
		rows = rows[:n]
		out.NextPageToken = encodeEmailCursor(rows[n-1].CreatedAt, rows[n-1].ID)
	}
	for i := range rows {
		out.Images = append(out.Images, imageProto(&rows[i]))
	}
	return out, nil
}

func (s *marketingAdminService) ListSavedBlocks(ctx context.Context, _ *emailv1.ListSavedBlocksRequest) (*emailv1.ListSavedBlocksResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the block library is not wired")
	}
	blocks, err := s.d.Library.ListSavedBlocks(ctx)
	if err != nil {
		return nil, s.internal(ctx, "list saved blocks", err)
	}
	out := &emailv1.ListSavedBlocksResponse{}
	for i := range blocks {
		out.Blocks = append(out.Blocks, savedBlockProto(&blocks[i]))
	}
	return out, nil
}

func (s *marketingAdminService) CreateSavedBlock(ctx context.Context, req *emailv1.CreateSavedBlockRequest) (*emailv1.CreateSavedBlockResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the block library is not wired")
	}
	b, err := s.d.Library.CreateSavedBlock(ctx, marketing.SavedBlockInput{
		Name: req.GetName(), Description: req.GetDescription(), BlocksJSON: req.GetBlocksJson(),
	}, req.GetActorEmail())
	if err != nil {
		return nil, s.broadcastErr(ctx, "create saved block", err)
	}
	return &emailv1.CreateSavedBlockResponse{Block: savedBlockProto(b)}, nil
}

func (s *marketingAdminService) UpdateSavedBlock(ctx context.Context, req *emailv1.UpdateSavedBlockRequest) (*emailv1.UpdateSavedBlockResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the block library is not wired")
	}
	b, err := s.d.Library.UpdateSavedBlock(ctx, req.GetId(), marketing.SavedBlockInput{
		Name: req.GetName(), Description: req.GetDescription(), BlocksJSON: req.GetBlocksJson(),
	}, req.GetActorEmail())
	if err != nil {
		return nil, s.broadcastErr(ctx, "update saved block", err)
	}
	return &emailv1.UpdateSavedBlockResponse{Block: savedBlockProto(b)}, nil
}

func (s *marketingAdminService) DeleteSavedBlock(ctx context.Context, req *emailv1.DeleteSavedBlockRequest) (*emailv1.DeleteSavedBlockResponse, error) {
	if s.d.Library == nil {
		return nil, status.Error(codes.Unimplemented, "the block library is not wired")
	}
	if err := s.d.Library.DeleteSavedBlock(ctx, req.GetId()); err != nil {
		return nil, s.notFoundOr(ctx, "delete saved block", err, "saved block not found")
	}
	return &emailv1.DeleteSavedBlockResponse{}, nil
}

func (s *marketingAdminService) ListReleases(ctx context.Context, _ *emailv1.ListReleasesRequest) (*emailv1.ListReleasesResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	list, err := s.d.Broadcasts.ListReleases(ctx)
	if err != nil {
		return nil, s.unavailable(ctx, "list releases", err)
	}
	out := &emailv1.ListReleasesResponse{}
	for _, r := range list {
		out.Releases = append(out.Releases, &emailv1.Release{
			Number: int32(r.Number), Title: r.Title, Summary: r.Summary, Date: r.Date, CoverUrl: r.CoverURL,
			Highlights: int32(r.Highlights), Fixes: int32(r.Fixes), BroadcastId: r.BroadcastID,
		})
	}
	return out, nil
}

func (s *marketingAdminService) CreateBroadcastFromRelease(ctx context.Context, req *emailv1.CreateBroadcastFromReleaseRequest) (*emailv1.CreateBroadcastFromReleaseResponse, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	b, err := s.d.Broadcasts.CreateFromRelease(ctx, int(req.GetNumber()), req.GetAudienceId(), req.GetTopic(), req.GetActorEmail())
	switch {
	case errors.Is(err, marketing.ErrNoRelease):
		return nil, status.Error(codes.NotFound, "no published release with that number")
	case errors.Is(err, marketing.ErrInvalid):
		return nil, status.Error(codes.InvalidArgument, err.Error())
	case err != nil:
		return nil, s.unavailable(ctx, "create broadcast from release", err)
	}
	out, err := s.broadcast(ctx, b.ID)
	return &emailv1.CreateBroadcastFromReleaseResponse{Broadcast: out}, err
}

// --- Mapping -----------------------------------------------------------------

// broadcast reads one broadcast as its proto, with its totals.
func (s *marketingAdminService) broadcast(ctx context.Context, id string) (*emailv1.Broadcast, error) {
	if err := s.broadcastsWired(); err != nil {
		return nil, err
	}
	b, err := s.d.BroadcastRepo.Get(ctx, id)
	if err != nil {
		return nil, s.notFoundOr(ctx, "get broadcast", err, "broadcast not found")
	}
	out, err := s.broadcastProtos(ctx, []models.EmailBroadcast{*b})
	if err != nil {
		return nil, s.internal(ctx, "get broadcast", err)
	}
	return out[0], nil
}

func (s *marketingAdminService) broadcastProtos(ctx context.Context, rows []models.EmailBroadcast) ([]*emailv1.Broadcast, error) {
	ids := make([]string, 0, len(rows))
	for _, b := range rows {
		ids = append(ids, b.ID)
	}
	totals, err := s.d.BroadcastRepo.Totals(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*emailv1.Broadcast, 0, len(rows))
	for i := range rows {
		b := &rows[i]
		t := totals[b.ID]
		out = append(out, &emailv1.Broadcast{
			Id: b.ID, Name: b.Name, Label: b.Label, Subject: b.Subject, PreviewText: b.PreviewText,
			FromName: b.FromName, ReplyTo: b.ReplyTo, Topic: b.Topic, AudienceId: b.AudienceID,
			ContentJson: string(b.Content), ContentVersion: int32(b.ContentVersion), ReleaseNumber: int32(b.ReleaseNumber),
			Status: string(b.Status), ScheduledAt: tsOrNil(b.ScheduledAt), StartedAt: tsOrNil(b.StartedAt),
			FinishedAt: tsOrNil(b.FinishedAt), CreatedBy: b.CreatedBy, UpdatedBy: b.UpdatedBy,
			CreatedAt: timestamppb.New(b.CreatedAt), UpdatedAt: timestamppb.New(b.UpdatedAt),
			Totals: &emailv1.BroadcastTotals{
				Sent: int32(t.Sent), Delivered: int32(t.Delivered), Opened: int32(t.Opened),
				Clicked: int32(t.Clicked), NotSent: int32(t.NotSent),
			},
			From: s.d.Broadcasts.From(b),
		})
	}
	return out, nil
}

func checkProtos(checks []marketing.Check) []*emailv1.BroadcastCheck {
	out := make([]*emailv1.BroadcastCheck, 0, len(checks))
	for _, c := range checks {
		out = append(out, &emailv1.BroadcastCheck{Key: c.Key, Level: c.Level, Message: c.Message, BlockId: c.BlockID})
	}
	return out
}

func funnelProto(f repository.BroadcastFunnel) *emailv1.BroadcastFunnel {
	return &emailv1.BroadcastFunnel{
		Sent: int32(f.Sent), Delivered: int32(f.Delivered), Opened: int32(f.Opened), Clicked: int32(f.Clicked),
		DeliveredRate: rate(f.Delivered, f.Sent), OpenRate: rate(f.Opened, f.Delivered), ClickRate: rate(f.Clicked, f.Delivered),
	}
}

func problemsProto(f repository.BroadcastFunnel) *emailv1.BroadcastProblems {
	return &emailv1.BroadcastProblems{
		Unsubscribed: int32(f.Unsubscribed), Bounced: int32(f.Bounced), Complained: int32(f.Complained),
		UnsubscribeRate: rate(f.Unsubscribed, f.Delivered), BounceRate: rate(f.Bounced, f.Delivered),
		ComplaintRate: rate(f.Complained, f.Delivered),
	}
}

// notSentProto counts who didn't get the broadcast, by reason: the contacts
// the audience left out when the send started, which have no email log, and
// the emails skipped or failed at send time.
func notSentProto(f repository.BroadcastFunnel, leftOut *models.BroadcastReach) *emailv1.BroadcastNotSent {
	out := &emailv1.BroadcastNotSent{
		TopicOff: int32(f.TopicOff), Suppressed: int32(f.Suppressed), Unconfirmed: int32(f.Unconfirmed),
		Stopped: int32(f.Stopped), Failed: int32(f.Failed),
	}
	if leftOut != nil {
		out.TopicOff += int32(leftOut.TopicOff)
		out.Suppressed += int32(leftOut.Suppressed)
		out.Unconfirmed += int32(leftOut.Unconfirmed)
	}
	return out
}

// rate is n of total as a fraction; 0 when total is.
func rate(n, total int) float64 {
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total)
}

func imageProto(im *models.EmailImage) *emailv1.EmailImage {
	return &emailv1.EmailImage{
		Id: im.ID, Url: im.URL, Width: int32(im.Width), Height: int32(im.Height), Bytes: int32(im.Bytes),
		ContentType: im.ContentType, Alt: im.Alt, UploadedBy: im.UploadedBy, CreatedAt: timestamppb.New(im.CreatedAt),
	}
}

func savedBlockProto(b *marketing.SavedBlock) *emailv1.SavedBlock {
	return &emailv1.SavedBlock{
		Id: b.ID, Name: b.Name, Description: b.Description, BlocksJson: string(b.Blocks), UsedIn: int32(b.UsedIn),
		CreatedBy: b.CreatedBy, CreatedAt: timestamppb.New(b.CreatedAt), UpdatedAt: timestamppb.New(b.UpdatedAt),
	}
}

func logStatuses(in []string) []models.EmailLogStatus {
	out := make([]models.EmailLogStatus, 0, len(in))
	for _, s := range in {
		out = append(out, models.EmailLogStatus(s))
	}
	return out
}

func tsOrNil(t *time.Time) *timestamppb.Timestamp {
	if t == nil {
		return nil
	}
	return timestamppb.New(*t)
}

// broadcastErr maps a broadcast change's failures to status codes.
func (s *marketingAdminService) broadcastErr(ctx context.Context, op string, err error) error {
	switch {
	case errors.Is(err, marketing.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, marketing.ErrNotReady), errors.Is(err, marketing.ErrChanged):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, repository.ErrBroadcastState):
		return status.Error(codes.FailedPrecondition, "the broadcast's status doesn't allow this: only a draft can be edited, scheduled or deleted, a scheduled broadcast cancelled, and a scheduled or sending one stopped")
	}
	return s.notFoundOr(ctx, op, err, "broadcast not found")
}

// unavailable is an outside service (the Sanity CDN) failing.
func (s *marketingAdminService) unavailable(ctx context.Context, op string, err error) error {
	_ = s.internal(ctx, op, err)
	return status.Error(codes.Unavailable, op+": the release source didn't answer")
}
