package feedback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// Prompt keys.
const (
	PromptFirstPost     = "first_post"
	PromptFirstCampaign = "first_campaign"
	PromptDay14         = "day_14"
)

// Prompt answer kinds: five faces (a 1–5 rating and an optional comment) or
// free text.
const (
	PromptAnswerFaces = "faces"
	PromptAnswerText  = "text"
)

// Prompt rules.
const (
	promptSpacing      = 24 * time.Hour
	promptDismissLimit = 3
	day14After         = 14 * 24 * time.Hour
)

var (
	// ErrUnknownPrompt names no prompt.
	ErrUnknownPrompt = errors.New("unknown prompt")
	// ErrPromptNotAvailable is an answer to a prompt that isn't due, was
	// already answered, or is switched off.
	ErrPromptNotAvailable = errors.New("this prompt can't be answered now")
)

// Prompt is a one-tap question shown after a milestone.
type Prompt struct {
	Key      string
	Question string
	Answer   string
}

// prompts in the order they are offered.
var prompts = []Prompt{
	{Key: PromptFirstPost, Question: "How did publishing your first post go?", Answer: PromptAnswerFaces},
	{Key: PromptFirstCampaign, Question: "How is your first campaign going?", Answer: PromptAnswerFaces},
	{Key: PromptDay14, Question: "You've used Ogen for two weeks. What one thing would make it better for you?", Answer: PromptAnswerText},
}

func promptByKey(key string) (Prompt, bool) {
	i := slices.IndexFunc(prompts, func(p Prompt) bool { return p.Key == key })
	if i < 0 {
		return Prompt{}, false
	}
	return prompts[i], true
}

// due reports whether the prompt's milestone has happened.
func due(key string, f repository.FeedbackPromptFacts, now time.Time) bool {
	switch key {
	case PromptFirstPost:
		return f.PublishedPost
	case PromptFirstCampaign:
		return f.LiveCampaign
	case PromptDay14:
		return !f.MemberSince.IsZero() && now.Sub(f.MemberSince) >= day14After
	default:
		return false
	}
}

// promptsOff reports whether the user dismissed promptDismissLimit prompts
// since they last answered one.
func promptsOff(states []models.FeedbackPromptState) bool {
	var lastAnswer time.Time
	for _, st := range states {
		if st.AnsweredAt != nil && st.AnsweredAt.After(lastAnswer) {
			lastAnswer = *st.AnsweredAt
		}
	}
	n := 0
	for _, st := range states {
		if st.DismissedAt != nil && st.DismissedAt.After(lastAnswer) {
			n++
		}
	}
	return n >= promptDismissLimit
}

// NextPrompt is the prompt to show the caller now, nil when none is: each
// prompt is shown once, at most one a day, none after three dismissals in a
// row, and only the ones switched on.
func (s *Service) NextPrompt(ctx context.Context, c Caller) (*Prompt, error) {
	settings, err := s.repo.Settings(ctx)
	if err != nil {
		return nil, err
	}
	states, err := s.repo.PromptStates(ctx, c.UserID)
	if err != nil {
		return nil, err
	}
	now := s.now()
	if promptsOff(states) {
		return nil, nil
	}
	shown := map[string]bool{}
	for _, st := range states {
		if st.ShownAt == nil {
			continue
		}
		if now.Sub(*st.ShownAt) < promptSpacing {
			return nil, nil
		}
		shown[st.Key] = true
	}
	var facts *repository.FeedbackPromptFacts
	for _, p := range prompts {
		if !settings.Prompts[p.Key] || shown[p.Key] {
			continue
		}
		if facts == nil {
			f, err := s.repo.PromptFacts(ctx, c.UserID)
			if err != nil {
				return nil, err
			}
			facts = &f
		}
		if due(p.Key, *facts, now) {
			return &p, nil
		}
	}
	return nil, nil
}

// MarkPromptShown records that the caller was shown the prompt.
func (s *Service) MarkPromptShown(ctx context.Context, c Caller, key string) error {
	if _, ok := promptByKey(key); !ok {
		return ErrUnknownPrompt
	}
	return s.repo.MarkPromptShown(ctx, c.UserID, key)
}

// DismissPrompt records that the caller dismissed the prompt.
func (s *Service) DismissPrompt(ctx context.Context, c Caller, key string) error {
	if _, ok := promptByKey(key); !ok {
		return ErrUnknownPrompt
	}
	return s.repo.MarkPromptDismissed(ctx, c.UserID, key)
}

// promptAnswer checks that the caller can answer in.PromptKey now and shapes
// in as that prompt's answer: a faces answer is praise when rated 4–5, else a
// bug, and the text prompt is an idea.
func (s *Service) promptAnswer(ctx context.Context, c Caller, in *Input) error {
	p, ok := promptByKey(in.PromptKey)
	if !ok {
		return ErrPromptNotAvailable
	}
	settings, err := s.repo.Settings(ctx)
	if err != nil {
		return err
	}
	states, err := s.repo.PromptStates(ctx, c.UserID)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(states, func(st models.FeedbackPromptState) bool { return st.Key == p.Key }); i >= 0 && states[i].AnsweredAt != nil {
		return ErrPromptNotAvailable
	}
	facts, err := s.repo.PromptFacts(ctx, c.UserID)
	if err != nil {
		return err
	}
	if !settings.Prompts[p.Key] || !due(p.Key, facts, s.now()) {
		return ErrPromptNotAvailable
	}
	if p.Answer == PromptAnswerText {
		if in.Rating != nil {
			return invalid("rating", "isn't accepted on this prompt")
		}
		in.Type = models.FeedbackTypeIdea
		return nil
	}
	if in.Rating == nil {
		return invalid("rating", "is required on this prompt")
	}
	in.Type = models.FeedbackTypeBug
	if *in.Rating >= 4 {
		in.Type = models.FeedbackTypePraise
	}
	if strings.TrimSpace(in.Message) == "" {
		in.Message = fmt.Sprintf("Rated %d out of 5", *in.Rating)
	}
	return nil
}
