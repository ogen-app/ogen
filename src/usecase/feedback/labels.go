package feedback

import (
	"strings"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
)

// maxTitleRunes bounds an item's title: the first line of its message.
const maxTitleRunes = 120

// StatusLabel is how a tester sees a status. Done reads by type: a bug is
// fixed, an idea shipped, a question answered, praise thanked.
func StatusLabel(s models.FeedbackStatus, t models.FeedbackType) string {
	switch s {
	case models.FeedbackStatusNew:
		return "Received"
	case models.FeedbackStatusInReview:
		return "Under review"
	case models.FeedbackStatusBacklog:
		return "Accepted"
	case models.FeedbackStatusInDevelopment:
		return "In progress"
	case models.FeedbackStatusDone:
		return doneLabel(t)
	case models.FeedbackStatusRejected:
		return "Not planned"
	case models.FeedbackStatusDuplicate:
		return "Merged"
	default:
		return ""
	}
}

func doneLabel(t models.FeedbackType) string {
	switch t {
	case models.FeedbackTypeBug:
		return "Fixed"
	case models.FeedbackTypeIdea:
		return "Shipped"
	case models.FeedbackTypeQuestion:
		return "Answered"
	case models.FeedbackTypePraise:
		return "Thanks"
	default:
		return "Done"
	}
}

// Title is the first line of a message, at most 120 runes.
func Title(message string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(message), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) <= maxTitleRunes {
		return line
	}
	return string([]rune(line)[:maxTitleRunes-1]) + "…"
}
