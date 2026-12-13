package feedback

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type fakeRepo struct {
	repository.FeedbackRepository
	created     *models.Feedback
	attachIDs   []string
	createErr   error
	campaignOK  bool
	postOK      bool
	mine        map[string]*models.Feedback
	timelines   map[string]repository.FeedbackTimeline
	original    *models.Feedback
	origTL      repository.FeedbackTimeline
	seen        []string
	seenThrough []time.Time
	listRows    []repository.FeedbackSummary
	counts      repository.FeedbackCounts
	refsAsked   [2]string
	// reports are the Assistant reports by answer id; raceReport, when set,
	// is a report a concurrent down vote commits just before Create.
	reports    map[string]*models.Feedback
	raceReport *models.Feedback
}

func (r *fakeRepo) Create(_ context.Context, f *models.Feedback, ids []string) error {
	if r.createErr != nil {
		return r.createErr
	}
	if f.AssistantMessageID != nil {
		if r.reports == nil {
			r.reports = map[string]*models.Feedback{}
		}
		if r.raceReport != nil {
			r.reports[*f.AssistantMessageID], r.raceReport = r.raceReport, nil
			return repository.ErrAssistantReportExists
		}
		if _, ok := r.reports[*f.AssistantMessageID]; ok {
			return repository.ErrAssistantReportExists
		}
		r.reports[*f.AssistantMessageID] = f
	}
	f.ID, f.Number = "fb1", 1042
	r.created, r.attachIDs = f, ids
	return nil
}

func (r *fakeRepo) AssistantReport(_ context.Context, messageID, _ string) (*models.Feedback, error) {
	if f, ok := r.reports[messageID]; ok {
		return f, nil
	}
	return nil, sql.ErrNoRows
}

func (r *fakeRepo) TenantRefs(_ context.Context, campaignID, postID string) (bool, bool, error) {
	r.refsAsked = [2]string{campaignID, postID}
	return r.campaignOK && campaignID != "", r.postOK && postID != "", nil
}

func (r *fakeRepo) GetMine(_ context.Context, id, _ string) (*models.Feedback, error) {
	if f, ok := r.mine[id]; ok {
		return f, nil
	}
	return nil, sql.ErrNoRows
}

func (r *fakeRepo) Attachments(context.Context, string) ([]models.FeedbackAttachment, error) {
	return nil, nil
}

func (r *fakeRepo) PublicTimeline(_ context.Context, id string) (repository.FeedbackTimeline, error) {
	return r.timelines[id], nil
}

func (r *fakeRepo) Original(context.Context, string) (*models.Feedback, repository.FeedbackTimeline, error) {
	if r.original == nil {
		return nil, repository.FeedbackTimeline{}, sql.ErrNoRows
	}
	return r.original, r.origTL, nil
}

func (r *fakeRepo) MarkSeen(_ context.Context, id string, through time.Time) error {
	r.seen = append(r.seen, id)
	r.seenThrough = append(r.seenThrough, through)
	return nil
}

func (r *fakeRepo) ListMine(_ context.Context, _ string, f repository.FeedbackListFilter) ([]repository.FeedbackSummary, error) {
	return r.listRows[:min(len(r.listRows), f.Limit)], nil
}

func (r *fakeRepo) CountMine(context.Context, string) (repository.FeedbackCounts, error) {
	return r.counts, nil
}

type fakeUsers struct{}

func (fakeUsers) GetByID(_ context.Context, id string) (*models.User, error) {
	return &models.User{ID: id, Name: "Ann", Email: "ann@example.com"}, nil
}

var caller = Caller{TenantID: "t1", AccountID: "a1", UserID: "u1", UserAgent: "Mozilla/5.0"}

func newSvc(r *fakeRepo) *Service {
	s := New(r, fakeUsers{}, "")
	s.now = func() time.Time { return time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC) }
	return s
}

func TestCreateStoresItemWithStampedContext(t *testing.T) {
	repo := &fakeRepo{campaignOK: true}
	svc := newSvc(repo)
	f, err := svc.Create(t.Context(), caller, Input{
		Type:    models.FeedbackTypeBug,
		Message: "  The calendar jumps\nwhen I drag a post  ",
		Details: map[string]any{"expected": " it stays put "},
		Context: ClientContext{
			Route: "/calendar", CampaignID: "c1", PostID: "p-foreign",
			IncludePost: true, ConsoleErrors: []string{"boom"}, SentryReplayID: "r1",
		},
		AttachmentIDs: []string{"att1"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if f.DisplayID() != "FB-1042" || f.Status != models.FeedbackStatusNew || f.Source != models.FeedbackSourceForm {
		t.Errorf("got %s %s %s", f.DisplayID(), f.Status, f.Source)
	}
	if f.Message != "The calendar jumps\nwhen I drag a post" {
		t.Errorf("message not trimmed: %q", f.Message)
	}
	if f.Details["expected"] != "it stays put" {
		t.Errorf("details = %v", f.Details)
	}
	if f.AuthorName != "Ann" || f.AuthorEmail != "ann@example.com" || f.AccountID != "a1" || *f.UserID != "u1" {
		t.Errorf("author snapshot = %q %q %q", f.AuthorName, f.AuthorEmail, f.AccountID)
	}
	c := f.Context
	if c["campaign_id"] != "c1" {
		t.Errorf("own campaign dropped: %v", c["campaign_id"])
	}
	if _, ok := c["post_id"]; ok {
		t.Errorf("foreign post kept: %v", c["post_id"])
	}
	if _, ok := c["console_errors"]; ok {
		t.Error("console errors kept though include_errors is off")
	}
	if _, ok := c["sentry_replay_id"]; ok {
		t.Error("replay id kept though include_replay is off")
	}
	if c["api_version"] != "dev" || c["tenant_id"] != "t1" || c["user_id"] != "u1" || c["user_agent"] != "Mozilla/5.0" {
		t.Errorf("server stamps = %v", c)
	}
	if c["received_at"] != "2026-12-11T10:00:00Z" {
		t.Errorf("received_at = %v", c["received_at"])
	}
	if len(repo.attachIDs) != 1 {
		t.Errorf("attachments not passed: %v", repo.attachIDs)
	}
}

func TestCreateDropsExcludedPostBeforeTheLookup(t *testing.T) {
	repo := &fakeRepo{postOK: true}
	if _, err := newSvc(repo).Create(t.Context(), caller, Input{
		Type: models.FeedbackTypeQuestion, Message: "how?", Context: ClientContext{PostID: "p1"},
	}); err != nil {
		t.Fatal(err)
	}
	if repo.refsAsked[1] != "" {
		t.Errorf("looked up an excluded post: %q", repo.refsAsked[1])
	}
	if _, ok := repo.created.Context["post_id"]; ok {
		t.Error("excluded post kept")
	}
}

func TestCreateValidation(t *testing.T) {
	long := strings.Repeat("x", MaxMessageRunes+1)
	cases := []struct {
		name  string
		in    Input
		field string
		err   error
	}{
		{"bad type", Input{Type: "complaint", Message: "x"}, "type", nil},
		{"empty message", Input{Type: models.FeedbackTypeBug, Message: "   "}, "message", nil},
		{"long message", Input{Type: models.FeedbackTypeBug, Message: long}, "message", nil},
		{"rating on a bug", Input{Type: models.FeedbackTypeBug, Message: "x", Rating: new(4)}, "rating", nil},
		{"rating out of range", Input{Type: models.FeedbackTypePraise, Message: "x", Rating: new(6)}, "rating", nil},
		{"bad impact", Input{Type: models.FeedbackTypeIdea, Message: "x", Details: map[string]any{"impact": "huge"}}, "details.impact", nil},
		{"key of another type", Input{Type: models.FeedbackTypeIdea, Message: "x", Details: map[string]any{"expected": "y"}}, "details.expected", nil},
		{"long expected", Input{Type: models.FeedbackTypeBug, Message: "x", Details: map[string]any{"expected": strings.Repeat("y", MaxExpectedRunes+1)}}, "details.expected", nil},
		{"quote_ok not bool", Input{Type: models.FeedbackTypePraise, Message: "x", Details: map[string]any{"quote_ok": "yes"}}, "details.quote_ok", nil},
		{"reasons on a form", Input{Type: models.FeedbackTypeBug, Message: "x", Details: map[string]any{"reasons": []any{"made_up"}}}, "details.reasons", nil},
		{"six attachments", Input{Type: models.FeedbackTypeBug, Message: "x", AttachmentIDs: []string{"1", "2", "3", "4", "5", "6"}}, "", ErrAttachmentInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeRepo{}
			_, err := newSvc(repo).Create(t.Context(), caller, tc.in)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
			} else {
				ve, ok := errors.AsType[*ValidationError](err)
				if !ok || ve.Field != tc.field {
					t.Fatalf("err = %v, want a validation error on %s", err, tc.field)
				}
			}
			if repo.created != nil {
				t.Error("stored invalid feedback")
			}
		})
	}
}

func TestCreateAcceptsValidDetailsAndRating(t *testing.T) {
	repo := &fakeRepo{}
	f, err := newSvc(repo).Create(t.Context(), caller, Input{
		Type: models.FeedbackTypePraise, Message: "love it", Rating: new(5),
		Details: map[string]any{"quote_ok": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if *f.Rating != 5 || f.Details["quote_ok"] != true {
		t.Errorf("rating %v details %v", *f.Rating, f.Details)
	}
	f, err = newSvc(repo).Create(t.Context(), caller, Input{
		Type: models.FeedbackTypeIdea, Message: "dark mode", Details: map[string]any{"impact": "saves_time"},
	})
	if err != nil || f.Details["impact"] != "saves_time" {
		t.Fatalf("idea: %v %v", err, f.Details)
	}
}

func TestCreateRefusesALargeContext(t *testing.T) {
	errs := make([]string, 20)
	for i := range errs {
		errs[i] = strings.Repeat("e", 500)
	}
	_, err := newSvc(&fakeRepo{}).Create(t.Context(), caller, Input{
		Type: models.FeedbackTypeBug, Message: "x",
		Context: ClientContext{IncludeErrors: true, ConsoleErrors: errs, Route: strings.Repeat("r", 30000)},
	})
	if !errors.Is(err, ErrContextTooLarge) {
		t.Fatalf("err = %v, want ErrContextTooLarge", err)
	}
}

func TestTrimConsoleErrorsKeepsTheLastTwenty(t *testing.T) {
	in := make([]string, 25)
	for i := range in {
		in[i] = string(rune('a' + i))
	}
	in[24] = strings.Repeat("z", 600)
	out := trimConsoleErrors(in)
	if len(out) != 20 || out[0] != "f" || len([]rune(out[19])) != 500 {
		t.Errorf("got %d errors, first %q, last %d runes", len(out), out[0], len([]rune(out[19])))
	}
}

func TestCreateMapsBindingFailure(t *testing.T) {
	repo := &fakeRepo{createErr: repository.ErrFeedbackAttachmentInvalid}
	_, err := newSvc(repo).Create(t.Context(), caller, Input{Type: models.FeedbackTypeBug, Message: "x", AttachmentIDs: []string{"a"}})
	if !errors.Is(err, ErrAttachmentInvalid) {
		t.Fatalf("err = %v", err)
	}
}

func TestStatusLabels(t *testing.T) {
	cases := []struct {
		s    models.FeedbackStatus
		t    models.FeedbackType
		want string
	}{
		{models.FeedbackStatusNew, models.FeedbackTypeBug, "Received"},
		{models.FeedbackStatusInReview, models.FeedbackTypeBug, "Under review"},
		{models.FeedbackStatusBacklog, models.FeedbackTypeIdea, "Accepted"},
		{models.FeedbackStatusInDevelopment, models.FeedbackTypeIdea, "In progress"},
		{models.FeedbackStatusDone, models.FeedbackTypeBug, "Fixed"},
		{models.FeedbackStatusDone, models.FeedbackTypeIdea, "Shipped"},
		{models.FeedbackStatusDone, models.FeedbackTypeQuestion, "Answered"},
		{models.FeedbackStatusDone, models.FeedbackTypePraise, "Thanks"},
		{models.FeedbackStatusRejected, models.FeedbackTypeIdea, "Not planned"},
		{models.FeedbackStatusDuplicate, models.FeedbackTypeBug, "Merged"},
	}
	for _, tc := range cases {
		if got := StatusLabel(tc.s, tc.t); got != tc.want {
			t.Errorf("StatusLabel(%s, %s) = %q, want %q", tc.s, tc.t, got, tc.want)
		}
	}
}

func TestTitle(t *testing.T) {
	if got := Title("  First line\nsecond"); got != "First line" {
		t.Errorf("got %q", got)
	}
	got := Title(strings.Repeat("é", 200))
	if n := len([]rune(got)); n != maxTitleRunes || !strings.HasSuffix(got, "…") {
		t.Errorf("got %d runes: %q", n, got)
	}
}

func TestGetMarksSeenAndMapsTimeline(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f := &models.Feedback{ID: "fb1", Number: 7, Type: models.FeedbackTypeBug, Status: models.FeedbackStatusDone, ActivityAt: t0.Add(2 * time.Hour)}
	repo := &fakeRepo{
		mine: map[string]*models.Feedback{"fb1": f},
		timelines: map[string]repository.FeedbackTimeline{"fb1": {
			Messages: []models.FeedbackMessage{{Body: "Fixed in 1.4", AuthorLabel: "Serhii · Ogen team", CreatedAt: t0.Add(2 * time.Hour)}},
			Events: []models.FeedbackEvent{
				{Kind: "status", FromStatus: "new", ToStatus: "in_review", CreatedAt: t0},
				{Kind: "status", FromStatus: "in_review", ToStatus: "done", CreatedAt: t0.Add(time.Hour)},
			},
		}},
	}
	d, err := newSvc(repo).Get(t.Context(), caller, "fb1")
	if err != nil {
		t.Fatal(err)
	}
	if d.StatusLabel != "Fixed" || len(d.Timeline) != 3 {
		t.Fatalf("label %q, %d entries", d.StatusLabel, len(d.Timeline))
	}
	if d.Timeline[0].ToLabel != "Under review" || d.Timeline[1].ToLabel != "Fixed" || d.Timeline[2].Kind != "message" {
		t.Errorf("timeline = %+v", d.Timeline)
	}
	// Seen through the activity the read saw, not the time of the call: a
	// reply landing after the read stays unread.
	if len(repo.seen) != 1 || !repo.seenThrough[0].Equal(f.ActivityAt) {
		t.Errorf("marked seen through %v, want the read's activity %v", repo.seenThrough, f.ActivityAt)
	}
	if _, err := newSvc(repo).Get(t.Context(), caller, "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("foreign id: %v", err)
	}
}

func TestTimelinePutsAChangeBeforeItsReply(t *testing.T) {
	at := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	got := timeline(repository.FeedbackTimeline{
		Messages: []models.FeedbackMessage{{Body: "Fixed in 1.4", CreatedAt: at}},
		Events:   []models.FeedbackEvent{{Kind: "status", FromStatus: "new", ToStatus: "done", CreatedAt: at}},
	}, models.FeedbackTypeBug)
	if len(got) != 2 || got[0].Kind != "status" || got[1].Kind != "message" {
		t.Errorf("timeline = %+v", got)
	}
}

func TestGetShowsADuplicateThroughItsOriginal(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	f := &models.Feedback{
		ID: "fb2", Type: models.FeedbackTypeBug, Status: models.FeedbackStatusDuplicate, MergedIntoID: new("fb1"),
	}
	repo := &fakeRepo{
		mine: map[string]*models.Feedback{"fb2": f},
		timelines: map[string]repository.FeedbackTimeline{"fb2": {Events: []models.FeedbackEvent{
			{Kind: "status", FromStatus: "new", ToStatus: "duplicate", CreatedAt: t0.Add(time.Hour)},
		}}},
		original: &models.Feedback{ID: "fb1", Number: 7, Status: models.FeedbackStatusInDevelopment, Message: "secret"},
		origTL: repository.FeedbackTimeline{Events: []models.FeedbackEvent{
			{Kind: "status", FromStatus: "new", ToStatus: "in_development", CreatedAt: t0},
		}},
	}
	d, err := newSvc(repo).Get(t.Context(), caller, "fb2")
	if err != nil {
		t.Fatal(err)
	}
	if d.Status != models.FeedbackStatusInDevelopment || d.StatusLabel != "In progress" || d.MergedInto != "FB-7" {
		t.Errorf("got %s %q %q", d.Status, d.StatusLabel, d.MergedInto)
	}
	if d.Feedback.Message == "secret" {
		t.Error("original's message shown")
	}
	if len(d.Timeline) != 2 || d.Timeline[0].ToLabel != "In progress" || d.Timeline[1].ToLabel != "Merged" {
		t.Errorf("timeline = %+v", d.Timeline)
	}
}

func TestListLabelsAndUnread(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	repo := &fakeRepo{listRows: []repository.FeedbackSummary{
		{Feedback: models.Feedback{ID: "a", Type: models.FeedbackTypeIdea, Status: models.FeedbackStatusBacklog, Message: "Idea\nmore", CreatedAt: t0, ActivityAt: t0.Add(time.Hour)}, ReplyCount: 1},
		{Feedback: models.Feedback{ID: "b", Type: models.FeedbackTypeBug, Status: models.FeedbackStatusNew, CreatedAt: t0, ActivityAt: t0}},
		{Feedback: models.Feedback{ID: "c", Type: models.FeedbackTypeBug, Status: models.FeedbackStatusDone, CreatedAt: t0, ActivityAt: t0.Add(time.Hour), TesterSeenAt: new(t0.Add(2 * time.Hour))}},
	}, counts: repository.FeedbackCounts{All: 7, Open: 4, Unread: 2}}
	page, err := newSvc(repo).List(t.Context(), caller, repository.FeedbackListFilter{Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextID != "" {
		t.Errorf("last page offers another: %q", page.NextID)
	}
	if page.Counts != repo.counts {
		t.Errorf("counts = %+v", page.Counts)
	}
	got := page.Items
	if !got[0].Unread || got[1].Unread || got[2].Unread {
		t.Errorf("unread = %v %v %v", got[0].Unread, got[1].Unread, got[2].Unread)
	}
	if got[0].StatusLabel != "Accepted" || got[0].Title != "Idea" || got[0].ReplyCount != 1 {
		t.Errorf("row = %+v", got[0])
	}
	page, _ = newSvc(repo).List(t.Context(), caller, repository.FeedbackListFilter{Limit: 2})
	if len(page.Items) != 2 || page.NextID != "b" {
		t.Errorf("page of 2: %d items, cursor %q", len(page.Items), page.NextID)
	}
}
