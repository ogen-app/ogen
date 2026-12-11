package feedback

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

var testNow = time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

// promptRepo is fakeRepo with settings, prompt states and facts.
type promptRepo struct {
	fakeRepo
	settings models.FeedbackSettings
	states   []models.FeedbackPromptState
	facts    repository.FeedbackPromptFacts
	updated  map[string]string
	notNew   bool
}

func (r *promptRepo) Settings(context.Context) (models.FeedbackSettings, error) {
	return r.settings, nil
}

func (r *promptRepo) PromptStates(context.Context, string) ([]models.FeedbackPromptState, error) {
	return r.states, nil
}

func (r *promptRepo) PromptFacts(context.Context, string) (repository.FeedbackPromptFacts, error) {
	return r.facts, nil
}

func (r *promptRepo) UpdateNew(_ context.Context, id, msg string, _ models.JSONMap) (bool, error) {
	if r.notNew {
		return false, nil
	}
	if r.updated == nil {
		r.updated = map[string]string{}
	}
	r.updated[id] = msg
	return true, nil
}

func newPromptRepo() *promptRepo {
	return &promptRepo{settings: models.FeedbackSettings{
		Prompts:         map[string]bool{PromptFirstPost: true, PromptFirstCampaign: true, PromptDay14: true},
		AssistantThumbs: true,
	}}
}

func at(d time.Duration) *time.Time { return new(testNow.Add(d)) }

func TestNextPrompt(t *testing.T) {
	member := testNow.Add(-20 * 24 * time.Hour)
	allDue := repository.FeedbackPromptFacts{PublishedPost: true, LiveCampaign: true, MemberSince: member}
	cases := []struct {
		name   string
		facts  repository.FeedbackPromptFacts
		states []models.FeedbackPromptState
		off    []string
		want   string
	}{
		{name: "nothing due", facts: repository.FeedbackPromptFacts{MemberSince: testNow.Add(-time.Hour)}, want: ""},
		{name: "first post first", facts: allDue, want: PromptFirstPost},
		{name: "campaign once the post prompt was shown", facts: allDue,
			states: []models.FeedbackPromptState{{Key: PromptFirstPost, ShownAt: at(-48 * time.Hour), AnsweredAt: at(-48 * time.Hour)}},
			want:   PromptFirstCampaign},
		{name: "a day between prompts", facts: allDue,
			states: []models.FeedbackPromptState{{Key: PromptFirstPost, ShownAt: at(-23 * time.Hour)}},
			want:   ""},
		{name: "day 14 after two weeks", facts: repository.FeedbackPromptFacts{MemberSince: member}, want: PromptDay14},
		{name: "day 14 not before", facts: repository.FeedbackPromptFacts{MemberSince: testNow.Add(-13 * 24 * time.Hour)}, want: ""},
		{name: "switched off", facts: allDue, off: []string{PromptFirstPost}, want: PromptFirstCampaign},
		{name: "three dismissals turn prompts off", facts: allDue,
			states: []models.FeedbackPromptState{
				{Key: "a", ShownAt: at(-96 * time.Hour), DismissedAt: at(-96 * time.Hour)},
				{Key: "b", ShownAt: at(-72 * time.Hour), DismissedAt: at(-72 * time.Hour)},
				{Key: "c", ShownAt: at(-48 * time.Hour), DismissedAt: at(-48 * time.Hour)},
			},
			want: ""},
		{name: "an answer resets the dismissals", facts: allDue,
			states: []models.FeedbackPromptState{
				{Key: "a", ShownAt: at(-96 * time.Hour), DismissedAt: at(-96 * time.Hour)},
				{Key: "b", ShownAt: at(-72 * time.Hour), DismissedAt: at(-72 * time.Hour)},
				{Key: "c", ShownAt: at(-60 * time.Hour), AnsweredAt: at(-60 * time.Hour)},
				{Key: "d", ShownAt: at(-48 * time.Hour), DismissedAt: at(-48 * time.Hour)},
			},
			want: PromptFirstPost},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newPromptRepo()
			repo.facts, repo.states = tc.facts, tc.states
			for _, k := range tc.off {
				repo.settings.Prompts[k] = false
			}
			svc := New(repo, fakeUsers{}, "")
			svc.now = func() time.Time { return testNow }
			p, err := svc.NextPrompt(t.Context(), caller)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if p != nil {
				got = p.Key
			}
			if got != tc.want {
				t.Errorf("prompt = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPromptAnswers(t *testing.T) {
	facts := repository.FeedbackPromptFacts{PublishedPost: true, MemberSince: testNow.Add(-20 * 24 * time.Hour)}
	cases := []struct {
		name     string
		in       Input
		states   []models.FeedbackPromptState
		wantType models.FeedbackType
		wantMsg  string
		wantErr  error
		field    string
	}{
		{name: "happy face is praise", in: Input{PromptKey: PromptFirstPost, Rating: new(5)}, wantType: models.FeedbackTypePraise, wantMsg: "Rated 5 out of 5"},
		{name: "sad face is a bug", in: Input{PromptKey: PromptFirstPost, Rating: new(2), Message: "slow"}, wantType: models.FeedbackTypeBug, wantMsg: "slow"},
		{name: "faces need a rating", in: Input{PromptKey: PromptFirstPost, Message: "x"}, field: "rating"},
		{name: "text prompt is an idea", in: Input{PromptKey: PromptDay14, Message: "bulk edit"}, wantType: models.FeedbackTypeIdea, wantMsg: "bulk edit"},
		{name: "no rating on text", in: Input{PromptKey: PromptDay14, Message: "x", Rating: new(3)}, field: "rating"},
		{name: "not due", in: Input{PromptKey: PromptFirstCampaign, Rating: new(4)}, wantErr: ErrPromptNotAvailable},
		{name: "unknown", in: Input{PromptKey: "nope", Rating: new(4)}, wantErr: ErrPromptNotAvailable},
		{name: "already answered", in: Input{PromptKey: PromptFirstPost, Rating: new(4)},
			states: []models.FeedbackPromptState{{Key: PromptFirstPost, AnsweredAt: at(-time.Hour)}}, wantErr: ErrPromptNotAvailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newPromptRepo()
			repo.facts, repo.states = facts, tc.states
			svc := New(repo, fakeUsers{}, "")
			svc.now = func() time.Time { return testNow }
			tc.in.Source = models.FeedbackSourcePrompt
			tc.in.Type = models.FeedbackTypeQuestion // ignored: the prompt decides
			f, err := svc.Create(t.Context(), caller, tc.in)
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
			case tc.field != "":
				if ve, ok := errors.AsType[*ValidationError](err); !ok || ve.Field != tc.field {
					t.Fatalf("err = %v, want a validation error on %s", err, tc.field)
				}
			default:
				if err != nil {
					t.Fatal(err)
				}
				if f.Type != tc.wantType || f.Message != tc.wantMsg || *f.PromptKey != tc.in.PromptKey {
					t.Errorf("got %s %q %v", f.Type, f.Message, f.PromptKey)
				}
			}
		})
	}
}

func TestConcurrentPromptAnswerIsRefused(t *testing.T) {
	repo := newPromptRepo()
	repo.facts = repository.FeedbackPromptFacts{PublishedPost: true}
	repo.createErr = repository.ErrPromptAnswered
	svc := New(repo, fakeUsers{}, "")
	_, err := svc.Create(t.Context(), caller, Input{Source: models.FeedbackSourcePrompt, PromptKey: PromptFirstPost, Rating: new(5)})
	if !errors.Is(err, ErrPromptNotAvailable) {
		t.Fatalf("err = %v, want ErrPromptNotAvailable", err)
	}
}

func TestPromptKeysMustBeKnown(t *testing.T) {
	svc := New(newPromptRepo(), fakeUsers{}, "")
	if err := svc.MarkPromptShown(t.Context(), caller, "nope"); !errors.Is(err, ErrUnknownPrompt) {
		t.Errorf("shown: %v", err)
	}
	if err := svc.DismissPrompt(t.Context(), caller, "nope"); !errors.Is(err, ErrUnknownPrompt) {
		t.Errorf("dismiss: %v", err)
	}
}

// fakeRatings is an in-memory AssistantRatingRepository.
type fakeRatings struct {
	msgs    map[string]*models.AssistantMessage
	ratings map[string]*models.AssistantMessageRating
}

func (f *fakeRatings) Message(_ context.Context, id string) (*models.AssistantMessage, error) {
	if m, ok := f.msgs[id]; ok {
		return m, nil
	}
	return nil, sql.ErrNoRows
}

func (f *fakeRatings) Get(_ context.Context, msgID, _ string) (*models.AssistantMessageRating, error) {
	return f.ratings[msgID], nil
}

func (f *fakeRatings) Upsert(_ context.Context, r *models.AssistantMessageRating) error {
	cp := *r
	f.ratings[r.MessageID] = &cp
	return nil
}

func (f *fakeRatings) Delete(_ context.Context, msgID, _ string) (bool, error) {
	_, ok := f.ratings[msgID]
	delete(f.ratings, msgID)
	return ok, nil
}

func TestRateAnswer(t *testing.T) {
	setup := func() (*promptRepo, *fakeRatings, *Service) {
		repo := newPromptRepo()
		ratings := &fakeRatings{
			msgs: map[string]*models.AssistantMessage{
				"answer":   {ID: "answer", Role: "model"},
				"question": {ID: "question", Role: "user"},
			},
			ratings: map[string]*models.AssistantMessageRating{},
		}
		repo.mine = map[string]*models.Feedback{}
		svc := New(repo, fakeUsers{}, "").WithRatings(ratings)
		return repo, ratings, svc
	}

	t.Run("an up vote sends nothing", func(t *testing.T) {
		repo, ratings, svc := setup()
		res, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingUp, Reasons: []string{"too_long"}})
		if err != nil {
			t.Fatal(err)
		}
		if repo.created != nil || res.FeedbackDisplayID != "" || len(ratings.ratings["answer"].Reasons) != 0 {
			t.Errorf("up vote created feedback or kept reasons: %+v", ratings.ratings["answer"])
		}
	})

	t.Run("a down vote without reasons sends nothing", func(t *testing.T) {
		repo, _, svc := setup()
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingDown}); err != nil {
			t.Fatal(err)
		}
		if repo.created != nil {
			t.Error("feedback created")
		}
	})

	t.Run("a down vote with reasons reports the answer, then updates it", func(t *testing.T) {
		repo, ratings, svc := setup()
		res, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{
			Value: models.AssistantRatingDown, Reasons: []string{"too_long", "made_up"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.FeedbackDisplayID != "FB-1042" {
			t.Errorf("display id = %q", res.FeedbackDisplayID)
		}
		f := repo.created
		if f == nil || f.Type != models.FeedbackTypeBug || f.Source != models.FeedbackSourceAssistant ||
			*f.AssistantMessageID != "answer" || f.Context["screen"] != "assistant" {
			t.Fatalf("report = %+v", f)
		}
		if f.Message != "The Assistant's answer was made things up, too long" {
			t.Errorf("message = %q", f.Message)
		}
		if got := ratings.ratings["answer"].FeedbackID; got == nil || *got != f.ID {
			t.Errorf("rating not linked: %v", got)
		}

		repo.created = nil
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingDown, Comment: "wrong dates"}); err != nil {
			t.Fatal(err)
		}
		if repo.created != nil || repo.updated[f.ID] != "wrong dates" {
			t.Errorf("second down vote: created %v, updated %v", repo.created, repo.updated)
		}

		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingUp}); err != nil {
			t.Fatal(err)
		}
		if got := ratings.ratings["answer"]; got.Value != models.AssistantRatingUp || got.FeedbackID == nil {
			t.Errorf("up vote dropped the report link: %+v", got)
		}
	})

	t.Run("a down vote that loses a race updates the winner's report", func(t *testing.T) {
		repo, ratings, svc := setup()
		winner := &models.Feedback{ID: "fb-winner", Number: 77, Status: models.FeedbackStatusNew}
		repo.raceReport = winner
		res, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingDown, Comment: "wrong"})
		if err != nil {
			t.Fatal(err)
		}
		if repo.created != nil || repo.updated["fb-winner"] != "wrong" || res.FeedbackDisplayID != "FB-77" {
			t.Errorf("created %v, updated %v, display %q", repo.created, repo.updated, res.FeedbackDisplayID)
		}
		if got := ratings.ratings["answer"].FeedbackID; got == nil || *got != "fb-winner" {
			t.Errorf("rating linked to %v", got)
		}
	})

	t.Run("a retry after a failed save finds the report it sent", func(t *testing.T) {
		repo, ratings, svc := setup()
		repo.reports = map[string]*models.Feedback{"answer": {ID: "fb-sent", Number: 5, Status: models.FeedbackStatusNew}}
		delete(ratings.ratings, "answer") // the rating row never saved
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingDown, Reasons: []string{"other"}}); err != nil {
			t.Fatal(err)
		}
		if repo.created != nil || repo.updated["fb-sent"] == "" {
			t.Errorf("created %v, updated %v", repo.created, repo.updated)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		repo, _, svc := setup()
		if _, err := svc.RateAnswer(t.Context(), caller, "question", RatingInput{Value: models.AssistantRatingUp}); !errors.Is(err, ErrNotFound) {
			t.Errorf("user message: %v", err)
		}
		if _, err := svc.RateAnswer(t.Context(), caller, "missing", RatingInput{Value: models.AssistantRatingUp}); !errors.Is(err, ErrNotFound) {
			t.Errorf("missing message: %v", err)
		}
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: "meh"}); err == nil {
			t.Error("bad value accepted")
		}
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingDown, Reasons: []string{"rude"}}); err == nil {
			t.Error("unknown reason accepted")
		}
		repo.settings.AssistantThumbs = false
		if _, err := svc.RateAnswer(t.Context(), caller, "answer", RatingInput{Value: models.AssistantRatingUp}); !errors.Is(err, ErrFeatureOff) {
			t.Errorf("switched off: %v", err)
		}
	})
}

type fakeRecent struct {
	events []models.ActivityEvent
	err    error
}

func (f fakeRecent) RecentForUser(context.Context, string, time.Time, int) ([]models.ActivityEvent, error) {
	return f.events, f.err
}

func TestRecentActionsOnlyWhenIncluded(t *testing.T) {
	ev := models.ActivityEvent{Category: "post", Type: "post_updated", EntityType: "post", EntityID: "p1", OccurredAt: testNow}
	for _, tc := range []struct {
		name    string
		include bool
		recent  fakeRecent
		want    int
	}{
		{"included", true, fakeRecent{events: []models.ActivityEvent{ev}}, 1},
		{"not included", false, fakeRecent{events: []models.ActivityEvent{ev}}, 0},
		{"read failed", true, fakeRecent{err: errors.New("analytics down")}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeRepo{}
			svc := newSvc(repo).WithRecentActivity(tc.recent)
			if _, err := svc.Create(t.Context(), caller, Input{
				Type: models.FeedbackTypeBug, Message: "x", Context: ClientContext{IncludeRecentActions: tc.include},
			}); err != nil {
				t.Fatal(err)
			}
			got, _ := repo.created.Context["recent_actions"].([]any)
			if len(got) != tc.want {
				t.Fatalf("recent_actions = %v", repo.created.Context["recent_actions"])
			}
			if tc.want == 1 && got[0].(map[string]any)["type"] != "post_updated" {
				t.Errorf("action = %v", got[0])
			}
		})
	}
}
