package platforms

import (
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

// Notes about a Telegram post that don't stop it publishing.
const (
	// NoteTelegramBotSender: in a group, members see Zernio's bot
	// ("Social Media Connector") as the sender, not the brand.
	NoteTelegramBotSender = "telegram_bot_sender"
	// NoteTelegramFormattingDowngraded: Telegram has no headings, lists or
	// dividers, so they go out as bold lines, plain bullets, or not at all.
	NoteTelegramFormattingDowngraded = "telegram_formatting_downgraded"
)

// TelegramUnpublishWindow is how long after sending a bot can still delete
// its post from a chat.
const TelegramUnpublishWindow = 48 * time.Hour

// TelegramNotes returns the notes for a Telegram post with this body, sent
// to a chat of this type ("" when the post names no account yet).
func TelegramNotes(content, chatType string) []string {
	var notes []string
	if chatType == models.ChatTypeGroup || chatType == models.ChatTypeSupergroup {
		notes = append(notes, NoteTelegramBotSender)
	}
	if hasTelegramDowngrades(content) {
		notes = append(notes, NoteTelegramFormattingDowngraded)
	}
	return notes
}

// hasTelegramDowngrades reports whether the body has a heading, a list item
// or a divider outside code.
func hasTelegramDowngrades(content string) bool {
	var fence codeFence
	for line := range strings.SplitSeq(content, "\n") {
		if delimiter, code := fence.next(line); delimiter || code {
			continue
		}
		if isRuleLine(strings.TrimSpace(line)) {
			return true
		}
		if mayHaveBlockMarker(line) && (reHeading.MatchString(line) || reBullet.MatchString(line) || reOrdered.MatchString(line)) {
			return true
		}
	}
	return false
}

// TelegramUnpublishUntil is the last moment a post published at publishedAt
// can be deleted from its chat, or nil when that moment has passed.
func TelegramUnpublishUntil(publishedAt *time.Time, now time.Time) *time.Time {
	if publishedAt == nil {
		return nil
	}
	until := publishedAt.Add(TelegramUnpublishWindow)
	if !until.After(now) {
		return nil
	}
	return &until
}
