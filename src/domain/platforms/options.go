package platforms

import (
	"errors"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Zernio slugs of the networks that take platform options.
const (
	ZernioTelegram  = "telegram"
	ZernioPinterest = "pinterest"
)

var (
	// ErrOptionUnsupported: the post sets an option its platform doesn't take.
	ErrOptionUnsupported = errors.New("platform_option_unsupported")
	// ErrTopicNeedsGroup: a forum topic on an account that isn't a supergroup.
	ErrTopicNeedsGroup = errors.New("topic_needs_group")
)

// ValidateOptions checks a post's platform options against its platform's
// Zernio slug and, for a forum topic, the chat type of its account ("" when
// the post names no account yet: the topic is checked once it does).
func ValidateOptions(zernioID, chatType string, o *models.PlatformOptions) error {
	if o.IsZero() {
		return nil
	}
	if pin := o.Pinterest; pin != nil {
		if zernioID != ZernioPinterest || pin.CoverKeyFrameMS != nil && *pin.CoverKeyFrameMS < 0 {
			return ErrOptionUnsupported
		}
	}
	if !o.HasTelegram() {
		return nil
	}
	if zernioID != ZernioTelegram {
		return ErrOptionUnsupported
	}
	if o.MessageThreadID < 0 {
		return ErrOptionUnsupported
	}
	if o.MessageThreadID > 0 && chatType != "" && chatType != models.ChatTypeSupergroup {
		return ErrTopicNeedsGroup
	}
	return nil
}
