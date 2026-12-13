// Package feedback is the feedback users send from inside Ogen: the rules for
// creating an item, the status labels testers see, and the reads behind "Your
// feedback".
package feedback

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"expvar"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

var (
	// ErrNotFound is an item that isn't the caller's.
	ErrNotFound = errors.New("feedback not found")
	// ErrAttachmentInvalid is more than MaxAttachments ids, or an id that is
	// unknown, another account's, already sent or purged.
	ErrAttachmentInvalid = errors.New("an attachment is missing, already sent, or not yours")
	// ErrContextTooLarge is a context over MaxContextBytes.
	ErrContextTooLarge = errors.New("context is too large")
)

var createdTotal = expvar.NewMap("ogen_feedback_created_total")

// defaultPageSize is the page size of a list that names none.
const defaultPageSize = 20

// UserLookup reads a workspace member, for the author snapshot.
type UserLookup interface {
	GetByID(ctx context.Context, id string) (*models.User, error)
}

// Caller is who is sending or reading: a member of the workspace in context.
type Caller struct {
	TenantID  string
	AccountID string
	UserID    string
	UserAgent string
}

// RecentActivity reads a user's latest activity events.
type RecentActivity interface {
	RecentForUser(ctx context.Context, userID string, since time.Time, limit int) ([]models.ActivityEvent, error)
}

// Service is the feedback use case.
type Service struct {
	repo       repository.FeedbackRepository
	users      UserLookup
	ratings    repository.AssistantRatingRepository
	recent     RecentActivity
	apiVersion string
	now        func() time.Time
}

// WithRecentActivity lets a sender include their recent actions in the
// context. Without it the switch is ignored.
func (s *Service) WithRecentActivity(r RecentActivity) *Service {
	s.recent = r
	return s
}

// New returns the service. apiVersion is the release stamped on every
// item's context; empty reads "dev".
func New(repo repository.FeedbackRepository, users UserLookup, apiVersion string) *Service {
	return &Service{repo: repo, users: users, apiVersion: cmp.Or(apiVersion, "dev"), now: time.Now}
}

// Create validates in and stores it as a new item of the caller's.
func (s *Service) Create(ctx context.Context, c Caller, in Input) (*models.Feedback, error) {
	if in.Source == "" {
		in.Source = models.FeedbackSourceForm
	}
	if in.Source == models.FeedbackSourcePrompt {
		if err := s.promptAnswer(ctx, c, &in); err != nil {
			return nil, err
		}
	}
	msg, details, err := normalize(in)
	if err != nil {
		return nil, err
	}
	fctx, err := s.buildContext(ctx, c, in.Context)
	if err != nil {
		return nil, err
	}
	u, err := s.users.GetByID(ctx, c.UserID)
	if err != nil {
		return nil, err
	}
	f := &models.Feedback{
		AccountID:   c.AccountID,
		UserID:      new(c.UserID),
		AuthorName:  u.Name,
		AuthorEmail: u.Email,
		Type:        in.Type,
		Source:      in.Source,
		Message:     msg,
		Details:     details,
		Rating:      in.Rating,
		Context:     fctx,
		Status:      models.FeedbackStatusNew,
	}
	if in.PromptKey != "" {
		f.PromptKey = new(in.PromptKey)
	}
	if in.AssistantMessageID != "" {
		f.AssistantMessageID = new(in.AssistantMessageID)
	}
	if err := s.repo.Create(ctx, f, in.AttachmentIDs); err != nil {
		switch {
		case errors.Is(err, repository.ErrFeedbackAttachmentInvalid):
			return nil, ErrAttachmentInvalid
		case errors.Is(err, repository.ErrPromptAnswered):
			return nil, ErrPromptNotAvailable
		}
		return nil, err
	}
	createdTotal.Add(string(f.Type)+"."+string(f.Source), 1)
	return f, nil
}

// Summary is a list row as a tester sees it.
type Summary struct {
	Feedback    models.Feedback
	StatusLabel string
	Title       string
	ReplyCount  int
	Unread      bool
}

// Page is one page of a tester's items. NextActivity / NextID are the cursor
// of the next page, zero on the last. Counts cover all the tester's items in
// the workspace, whatever the page's filter.
type Page struct {
	Items        []Summary
	NextActivity time.Time
	NextID       string
	Counts       repository.FeedbackCounts
}

// List pages the caller's items in the workspace in context. It reads one row
// past the page to know whether another page follows.
func (s *Service) List(ctx context.Context, c Caller, f repository.FeedbackListFilter) (Page, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = defaultPageSize
	}
	f.Limit = limit + 1
	rows, err := s.repo.ListMine(ctx, c.AccountID, f)
	if err != nil {
		return Page{}, err
	}
	counts, err := s.repo.CountMine(ctx, c.AccountID)
	if err != nil {
		return Page{}, err
	}
	more := len(rows) > limit
	rows = rows[:min(len(rows), limit)]
	page := Page{Items: make([]Summary, 0, len(rows)), Counts: counts}
	for _, r := range rows {
		page.Items = append(page.Items, Summary{
			Feedback:    r.Feedback,
			StatusLabel: StatusLabel(r.Status, r.Type),
			Title:       Title(r.Message),
			ReplyCount:  r.ReplyCount,
			Unread:      unread(&r.Feedback),
		})
	}
	if more {
		last := rows[len(rows)-1]
		page.NextActivity, page.NextID = last.ActivityAt, last.ID
	}
	return page, nil
}

// unread reports public activity the tester hasn't opened the item since.
func unread(f *models.Feedback) bool {
	seen := f.CreatedAt
	if f.TesterSeenAt != nil {
		seen = *f.TesterSeenAt
	}
	return f.ActivityAt.After(seen)
}

// TimelineEntry is one reply or status change a tester sees. Kind is
// "message" or "status".
type TimelineEntry struct {
	Kind        string
	Body        string
	AuthorLabel string
	FromLabel   string
	ToLabel     string
	ReasonLabel string
	At          time.Time
}

// Detail is one item as its tester sees it. For a duplicate, Status and
// StatusLabel are the original's, the timeline includes the original's, and
// MergedInto is its display id.
type Detail struct {
	Feedback    *models.Feedback
	Status      models.FeedbackStatus
	StatusLabel string
	Attachments []models.FeedbackAttachment
	Timeline    []TimelineEntry
	MergedInto  string
}

// Get reads one of the caller's items and marks it seen.
func (s *Service) Get(ctx context.Context, c Caller, id string) (*Detail, error) {
	f, err := s.repo.GetMine(ctx, id, c.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	atts, err := s.repo.Attachments(ctx, f.ID)
	if err != nil {
		return nil, err
	}
	own, err := s.repo.PublicTimeline(ctx, f.ID)
	if err != nil {
		return nil, err
	}
	d := &Detail{
		Feedback:    f,
		Status:      f.Status,
		StatusLabel: StatusLabel(f.Status, f.Type),
		Attachments: atts,
		Timeline:    timeline(own, f.Type),
	}
	if err := s.redirect(ctx, d); err != nil {
		return nil, err
	}
	// Seen through the activity this read covered: a reply that lands after
	// it stays unread.
	if err := s.repo.MarkSeen(ctx, f.ID, f.ActivityAt); err != nil {
		return nil, err
	}
	return d, nil
}

// redirect shows a merged item through its original: the original's status
// and public timeline, never its author, message or files.
func (s *Service) redirect(ctx context.Context, d *Detail) error {
	f := d.Feedback
	if f.Status != models.FeedbackStatusDuplicate || f.MergedIntoID == nil {
		return nil
	}
	orig, t, err := s.repo.Original(ctx, *f.MergedIntoID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	d.Status = orig.Status
	d.StatusLabel = StatusLabel(orig.Status, f.Type)
	d.MergedInto = orig.DisplayID()
	d.Timeline = append(d.Timeline, timeline(t, f.Type)...)
	slices.SortStableFunc(d.Timeline, func(a, b TimelineEntry) int { return a.At.Compare(b.At) })
	return nil
}

// timeline maps replies and status changes to entries, oldest first, with
// status labels read for type t.
func timeline(t repository.FeedbackTimeline, typ models.FeedbackType) []TimelineEntry {
	// Events go first, so a change and the reply written with it (same time)
	// read as the change, then the reply that explains it.
	out := make([]TimelineEntry, 0, len(t.Messages)+len(t.Events))
	for _, e := range t.Events {
		out = append(out, TimelineEntry{
			Kind:        models.FeedbackEventStatus,
			FromLabel:   StatusLabel(e.FromStatus, typ),
			ToLabel:     StatusLabel(e.ToStatus, typ),
			ReasonLabel: ReasonLabel(e.Reason),
			At:          e.CreatedAt,
		})
	}
	for _, m := range t.Messages {
		out = append(out, TimelineEntry{Kind: "message", Body: m.Body, AuthorLabel: m.AuthorLabel, At: m.CreatedAt})
	}
	slices.SortStableFunc(out, func(a, b TimelineEntry) int { return a.At.Compare(b.At) })
	return out
}

// Settings reads the platform's feedback settings.
func (s *Service) Settings(ctx context.Context) (models.FeedbackSettings, error) {
	return s.repo.Settings(ctx)
}
