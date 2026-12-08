package queues

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// botLostMarkers are the Telegram errors that mean Zernio's bot can't post in
// the chat any more: it was removed, or lost its admin rights.
var botLostMarkers = []string{
	"bot is not a member",
	"bot was kicked",
	"not enough rights",
	"need administrator rights",
	"have no rights to send",
	"chat not found",
}

// telegramBotLost reports whether a Telegram publish error says the bot can't
// post in the chat.
func telegramBotLost(msg string) bool {
	m := strings.ToLower(msg)
	for _, marker := range botLostMarkers {
		if strings.Contains(m, marker) {
			return true
		}
	}
	return false
}

// noteTelegramFailure records on the account that its bot lost access, when
// msg says so. The health sweep then tells the owners, once per episode.
func (d ZernioDeps) noteTelegramFailure(ctx context.Context, accountID, msg string) {
	if d.TelegramChats == nil || accountID == "" || !telegramBotLost(msg) {
		return
	}
	newly, err := d.TelegramChats.SetPublishIssue(ctx, accountID, models.PublishIssueBotNotAdmin, time.Now().UTC())
	if err != nil {
		slog.WarnContext(ctx, "telegram: publish issue not recorded", logging.AttrComponent, "zernio.publish", "account_id", accountID, logging.AttrError, err)
		return
	}
	if newly {
		slog.InfoContext(ctx, "telegram: bot lost access to the chat", logging.AttrComponent, "zernio.publish", "account_id", accountID)
	}
}

// noteTelegramSuccess clears the account's publish issue: a post went out.
func (d ZernioDeps) noteTelegramSuccess(ctx context.Context, accountID string) {
	if d.TelegramChats == nil || accountID == "" {
		return
	}
	if err := d.TelegramChats.ClearPublishIssue(ctx, accountID); err != nil {
		slog.WarnContext(ctx, "telegram: publish issue not cleared", logging.AttrComponent, "zernio.publish", "account_id", accountID, logging.AttrError, err)
	}
}

// noteTelegramOutcomes applies a finished job's Telegram outcomes to their
// accounts. fallbackAccount names the account when Zernio leaves it out.
func (d ZernioDeps) noteTelegramOutcomes(ctx context.Context, outcomes []zernio.PlatformOutcome, published bool, fallbackAccount string) {
	for _, o := range outcomes {
		if o.Platform != platforms.ZernioTelegram {
			continue
		}
		account := o.AccountID
		if account == "" {
			account = fallbackAccount
		}
		if published {
			d.noteTelegramSuccess(ctx, account)
		} else {
			d.noteTelegramFailure(ctx, account, o.ErrorMessage)
		}
	}
}
