package feedback

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
)

type settingsRepo struct {
	fakeAdminRepo
	saved    *models.FeedbackSettings
	awaiting []repository.FeedbackReplyAwaiting
	cutoff   time.Time
	marked   map[string]time.Time
}

func (r *settingsRepo) UpdateSettings(_ context.Context, s models.FeedbackSettings) (models.FeedbackSettings, error) {
	r.saved = &s
	return s, nil
}

func (r *settingsRepo) RepliesAwaitingEmail(_ context.Context, before time.Time, _ int) ([]repository.FeedbackReplyAwaiting, error) {
	r.cutoff = before
	return r.awaiting, nil
}

func (r *settingsRepo) MarkReplyEmailSent(_ context.Context, sent map[string]time.Time) error {
	if r.marked == nil {
		r.marked = map[string]time.Time{}
	}
	maps.Copy(r.marked, sent)
	return nil
}

type replyEmailer struct{ sent []sentEmail }

func (e *replyEmailer) EnqueueFeedbackEmail(_ context.Context, userID, _, templateKey, _ string, view models.FeedbackEmailView) error {
	e.sent = append(e.sent, sentEmail{userID, templateKey, view.Items})
	return nil
}

func TestUpdateSettings(t *testing.T) {
	good := models.FeedbackSettings{Prompts: map[string]bool{"first_post": true}, AssistantThumbs: true, AttachmentRetentionDays: 90, SignAs: " {first_name} at Ogen "}
	repo := &settingsRepo{}
	a := NewAdmin(repo, fakeSettings{}, nil, nil, nil, "")
	st, err := a.UpdateSettings(t.Context(), good, admin)
	if err != nil {
		t.Fatal(err)
	}
	if st.SignAs != "{first_name} at Ogen" || len(st.Prompts) != 3 || !st.Prompts["first_post"] || st.Prompts["day_14"] {
		t.Errorf("saved = %+v", st)
	}
	cases := []struct {
		name  string
		edit  func(*models.FeedbackSettings)
		field string
	}{
		{"unknown prompt", func(s *models.FeedbackSettings) { s.Prompts = map[string]bool{"weekly": true} }, "prompts"},
		{"retention too short", func(s *models.FeedbackSettings) { s.AttachmentRetentionDays = 7 }, "attachment_retention_days"},
		{"retention too long", func(s *models.FeedbackSettings) { s.AttachmentRetentionDays = 400 }, "attachment_retention_days"},
		{"no first name", func(s *models.FeedbackSettings) { s.SignAs = "The Ogen team" }, "sign_as"},
		{"long sign_as", func(s *models.FeedbackSettings) { s.SignAs = "{first_name} " + strings.Repeat("x", 60) }, "sign_as"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := good
			tc.edit(&s)
			_, err := a.UpdateSettings(t.Context(), s, admin)
			if ve, ok := errors.AsType[*ValidationError](err); !ok || ve.Field != tc.field {
				t.Fatalf("err = %v, want a validation error on %s", err, tc.field)
			}
		})
	}
}

func TestInsightsDefaultsAndValidation(t *testing.T) {
	a := NewAdmin(&settingsRepo{}, fakeSettings{}, nil, nil, nil, "")
	to := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if _, err := a.Insights(t.Context(), repository.FeedbackInsightsFilter{From: to, To: to}); err == nil {
		t.Error("empty range accepted")
	}
	if _, err := a.Insights(t.Context(), repository.FeedbackInsightsFilter{Types: []string{"rant"}}); err == nil {
		t.Error("unknown type accepted")
	}
}

type insightsRepo struct {
	settingsRepo
	got repository.FeedbackInsightsFilter
}

func (r *insightsRepo) Insights(_ context.Context, f repository.FeedbackInsightsFilter) (repository.FeedbackInsights, error) {
	r.got = f
	return repository.FeedbackInsights{}, nil
}

func TestInsightsDefaultsToTheLast30Days(t *testing.T) {
	repo := &insightsRepo{}
	a := NewAdmin(repo, fakeSettings{}, nil, nil, nil, "")
	if _, err := a.Insights(t.Context(), repository.FeedbackInsightsFilter{}); err != nil {
		t.Fatal(err)
	}
	if d := repo.got.To.Sub(repo.got.From); d != 30*24*time.Hour || time.Since(repo.got.To) > time.Minute {
		t.Errorf("range = %v .. %v", repo.got.From, repo.got.To)
	}
}

func awaiting(id, member, tenant, reply string, typ models.FeedbackType) repository.FeedbackReplyAwaiting {
	r := repository.FeedbackReplyAwaiting{
		Feedback: models.Feedback{ID: id, Number: 3, Type: typ, Status: models.FeedbackStatusInReview, Message: "Item " + id},
		MemberID: member, ReplyID: "r-" + id, ReplyBody: reply, ReplyAuthorLabel: "Serhii · Ogen team",
		ReplyAt: time.Date(2026, 12, 9, 10, int(id[0]-'a'), 0, 0, time.UTC),
	}
	r.TenantID = tenant
	return r
}

func TestReplyEmailsOneEmailPerTester(t *testing.T) {
	repo := &settingsRepo{awaiting: []repository.FeedbackReplyAwaiting{
		awaiting("a", "ann", "t1", "Which browser?", models.FeedbackTypeBug),
		awaiting("b", "cat", "t2", "Thanks!", models.FeedbackTypePraise),
		awaiting("c", "ann", "t1", "Can you share a file?", models.FeedbackTypeBug),
	}}
	e := &replyEmailer{}
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	s := NewReplyEmails(repo, e, "https://app.example/")
	s.Now = func() time.Time { return now }
	if err := s.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !repo.cutoff.Equal(now.Add(-24 * time.Hour)) {
		t.Errorf("cutoff = %v", repo.cutoff)
	}
	if len(e.sent) != 2 || e.sent[0].user != "ann" || len(e.sent[0].items) != 2 || e.sent[1].user != "cat" {
		t.Fatalf("emails = %+v", e.sent)
	}
	it := e.sent[0].items[0]
	if e.sent[0].template != templates.KeyFeedbackReply || it.Message != "Which browser?" || it.Label != "Under review" || it.URL != "https://app.example/feedback/a" {
		t.Errorf("item = %+v", it)
	}
	// Each item is stamped with the time of the reply its tester was told
	// about, so only a later reply emails them again.
	for _, r := range repo.awaiting {
		if at, ok := repo.marked[r.ID]; !ok || !at.Equal(r.ReplyAt) {
			t.Errorf("%s marked at %v, want %v", r.ID, at, r.ReplyAt)
		}
	}
}
