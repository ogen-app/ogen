package feedback

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Limits on what a user sends.
const (
	MaxMessageRunes  = 5000
	MaxExpectedRunes = 1000
	MaxAttachments   = 5
)

// Idea impacts: how much an idea would help.
var ideaImpacts = []string{"nice_to_have", "saves_time", "blocking"}

// AssistantReasons are why an Assistant answer was bad.
var AssistantReasons = []string{"made_up", "off_brand", "ignored_request", "too_long", "other"}

// ValidationError is input the API refuses, naming the field.
type ValidationError struct {
	Field string
	Msg   string
}

func (e *ValidationError) Error() string { return e.Field + ": " + e.Msg }

func invalid(field, format string, args ...any) error {
	return &ValidationError{Field: field, Msg: fmt.Sprintf(format, args...)}
}

// Input is a piece of feedback as a user sends it.
type Input struct {
	Type          models.FeedbackType
	Source        models.FeedbackSource
	Message       string
	Details       map[string]any
	Rating        *int
	AttachmentIDs []string
	Context       ClientContext
	PromptKey     string
	// AssistantMessageID links a report from a thumbs-down to the answer.
	AssistantMessageID string
}

// normalize trims and validates in, returning the message and details to
// store.
func normalize(in Input) (string, models.JSONMap, error) {
	if !in.Type.Valid() {
		return "", nil, invalid("type", "must be bug, idea, question or praise")
	}
	if !in.Source.Valid() {
		return "", nil, invalid("source", "must be form or prompt")
	}
	msg := strings.TrimSpace(in.Message)
	if msg == "" {
		return "", nil, invalid("message", "is required")
	}
	if utf8.RuneCountInString(msg) > MaxMessageRunes {
		return "", nil, invalid("message", "must be at most %d characters", MaxMessageRunes)
	}
	if err := checkRating(in); err != nil {
		return "", nil, err
	}
	if len(in.AttachmentIDs) > MaxAttachments {
		return "", nil, ErrAttachmentInvalid
	}
	details, err := normalizeDetails(in.Type, in.Source, in.Details)
	if err != nil {
		return "", nil, err
	}
	return msg, details, nil
}

// checkRating accepts a 1–5 rating on praise and on prompt answers only.
func checkRating(in Input) error {
	if in.Rating == nil {
		return nil
	}
	if in.Type != models.FeedbackTypePraise && in.Source != models.FeedbackSourcePrompt {
		return invalid("rating", "is only accepted on praise")
	}
	if r := *in.Rating; r < 1 || r > 5 {
		return invalid("rating", "must be 1 to 5")
	}
	return nil
}

// normalizeDetails keeps the details the type allows, validated, and refuses
// any other key.
func normalizeDetails(t models.FeedbackType, src models.FeedbackSource, in map[string]any) (models.JSONMap, error) {
	out := models.JSONMap{}
	for _, key := range slices.Sorted(maps.Keys(in)) {
		v := in[key]
		field := "details." + key
		switch {
		case key == "expected" && t == models.FeedbackTypeBug:
			s, ok := v.(string)
			if !ok {
				return nil, invalid(field, "must be text")
			}
			s = strings.TrimSpace(s)
			if utf8.RuneCountInString(s) > MaxExpectedRunes {
				return nil, invalid(field, "must be at most %d characters", MaxExpectedRunes)
			}
			if s != "" {
				out[key] = s
			}
		case key == "impact" && t == models.FeedbackTypeIdea:
			s, ok := v.(string)
			if !ok || !slices.Contains(ideaImpacts, s) {
				return nil, invalid(field, "must be nice_to_have, saves_time or blocking")
			}
			out[key] = s
		case key == "quote_ok" && t == models.FeedbackTypePraise:
			b, ok := v.(bool)
			if !ok {
				return nil, invalid(field, "must be true or false")
			}
			out[key] = b
		case key == "reasons" && src == models.FeedbackSourceAssistant:
			reasons, err := assistantReasons(v)
			if err != nil {
				return nil, invalid(field, "%s", err.Error())
			}
			out[key] = reasons
		default:
			return nil, invalid(field, "is not accepted on %s feedback", t)
		}
	}
	return out, nil
}

func assistantReasons(v any) ([]string, error) {
	var raw []string
	switch vs := v.(type) {
	case []string:
		raw = vs
	case []any:
		for _, r := range vs {
			s, ok := r.(string)
			if !ok {
				return nil, fmt.Errorf("must be a list of reasons")
			}
			raw = append(raw, s)
		}
	default:
		return nil, fmt.Errorf("must be a list of reasons")
	}
	for _, r := range raw {
		if !slices.Contains(AssistantReasons, r) {
			return nil, fmt.Errorf("unknown reason %q", r)
		}
	}
	return slices.Compact(slices.Sorted(slices.Values(raw))), nil
}
