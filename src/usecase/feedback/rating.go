package feedback

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// ErrFeatureOff is a rating while Assistant thumbs are switched off.
var ErrFeatureOff = errors.New("rating Assistant answers is switched off")

// assistantModelRole is the role of an Assistant answer.
const assistantModelRole = "model"

// reasonLabels word the reasons in the message of feedback created from a
// rating without a comment.
var reasonLabels = map[string]string{
	"made_up":         "made things up",
	"off_brand":       "off brand",
	"ignored_request": "ignored what I asked",
	"too_long":        "too long",
	"other":           "other",
}

// RatingInput is a thumbs up or down; Reasons and Comment come with a down
// vote.
type RatingInput struct {
	Value   models.AssistantRatingValue
	Reasons []string
	Comment string
}

// RatingResult is the stored rating and the display id of the feedback a
// down vote created, if any.
type RatingResult struct {
	Value             models.AssistantRatingValue
	FeedbackDisplayID string
}

// WithRatings enables Assistant ratings.
func (s *Service) WithRatings(r repository.AssistantRatingRepository) *Service {
	s.ratings = r
	return s
}

// RateAnswer stores the caller's thumbs on an Assistant answer. A down vote
// with reasons or a comment creates a bug report linked to the answer, or
// updates it while the Ogen team hasn't started on it. Changing the vote
// later keeps the report.
func (s *Service) RateAnswer(ctx context.Context, c Caller, messageID string, in RatingInput) (RatingResult, error) {
	if err := s.ratingAllowed(ctx, messageID); err != nil {
		return RatingResult{}, err
	}
	if !in.Value.Valid() {
		return RatingResult{}, invalid("value", "must be up or down")
	}
	reasons, comment, err := ratingDetails(in)
	if err != nil {
		return RatingResult{}, err
	}
	prev, err := s.ratings.Get(ctx, messageID, c.UserID)
	if err != nil {
		return RatingResult{}, err
	}
	r := &models.AssistantMessageRating{
		MessageID: messageID, UserID: c.UserID, Value: in.Value,
		Reasons: reasons, Comment: comment,
	}
	if prev != nil {
		r.FeedbackID = prev.FeedbackID
	}
	res := RatingResult{Value: r.Value}
	if in.Value == models.AssistantRatingDown && (len(reasons) > 0 || comment != "") {
		if res.FeedbackDisplayID, err = s.reportAnswer(ctx, c, r); err != nil {
			return RatingResult{}, err
		}
	}
	if err := s.ratings.Upsert(ctx, r); err != nil {
		return RatingResult{}, err
	}
	if res.FeedbackDisplayID == "" && r.FeedbackID != nil {
		if f, err := s.repo.GetMine(ctx, *r.FeedbackID, c.AccountID); err == nil {
			res.FeedbackDisplayID = f.DisplayID()
		}
	}
	return res, nil
}

// ClearRating removes the caller's thumbs on an Assistant answer. A report
// it created stays.
func (s *Service) ClearRating(ctx context.Context, c Caller, messageID string) error {
	if err := s.ratingAllowed(ctx, messageID); err != nil {
		return err
	}
	_, err := s.ratings.Delete(ctx, messageID, c.UserID)
	return err
}

// ratingAllowed checks that thumbs are on and messageID is an Assistant
// answer in the caller's workspace.
func (s *Service) ratingAllowed(ctx context.Context, messageID string) error {
	if s.ratings == nil {
		return ErrFeatureOff
	}
	settings, err := s.repo.Settings(ctx)
	if err != nil {
		return err
	}
	if !settings.AssistantThumbs {
		return ErrFeatureOff
	}
	m, err := s.ratings.Message(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if m.Role != assistantModelRole {
		return ErrNotFound
	}
	return nil
}

// ratingDetails validates a vote's reasons and comment; an up vote keeps
// neither.
func ratingDetails(in RatingInput) (models.StringSlice, string, error) {
	if in.Value == models.AssistantRatingUp {
		return models.StringSlice{}, "", nil
	}
	reasons, err := assistantReasons(in.Reasons)
	if err != nil {
		return nil, "", invalid("reasons", "%s", err.Error())
	}
	comment := strings.TrimSpace(in.Comment)
	if utf8.RuneCountInString(comment) > MaxMessageRunes {
		return nil, "", invalid("comment", "must be at most %d characters", MaxMessageRunes)
	}
	return reasons, comment, nil
}

// reportAnswer creates the bug report of a down vote, or updates the
// caller's existing report on the answer while it is still new, and links r
// to it. There is one report per answer and account, kept by a unique index:
// a concurrent or retried down vote finds it rather than sending another.
func (s *Service) reportAnswer(ctx context.Context, c Caller, r *models.AssistantMessageRating) (string, error) {
	msg := r.Comment
	if msg == "" {
		labels := make([]string, 0, len(r.Reasons))
		for _, reason := range r.Reasons {
			labels = append(labels, reasonLabels[reason])
		}
		msg = "The Assistant's answer was " + strings.Join(labels, ", ")
	}
	details := map[string]any{"reasons": []string(r.Reasons)}
	report, err := s.assistantReport(ctx, c, r.MessageID)
	if err != nil {
		return "", err
	}
	if report == nil {
		f, err := s.Create(ctx, c, Input{
			Type:               models.FeedbackTypeBug,
			Source:             models.FeedbackSourceAssistant,
			Message:            msg,
			Details:            details,
			Context:            ClientContext{Screen: "assistant"},
			AssistantMessageID: r.MessageID,
		})
		if err == nil {
			r.FeedbackID = &f.ID
			return f.DisplayID(), nil
		}
		if !errors.Is(err, repository.ErrAssistantReportExists) {
			return "", err
		}
		// A concurrent down vote sent it first.
		if report, err = s.assistantReport(ctx, c, r.MessageID); err != nil || report == nil {
			return "", cmp.Or(err, repository.ErrAssistantReportExists)
		}
	}
	if _, err := s.repo.UpdateNew(ctx, report.ID, msg, details); err != nil {
		return "", err
	}
	r.FeedbackID = &report.ID
	return report.DisplayID(), nil
}

// assistantReport is the caller's report on an answer, nil when there is
// none.
func (s *Service) assistantReport(ctx context.Context, c Caller, messageID string) (*models.Feedback, error) {
	f, err := s.repo.AssistantReport(ctx, messageID, c.AccountID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return f, err
}
