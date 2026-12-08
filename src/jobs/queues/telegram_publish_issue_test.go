package queues

import (
	"context"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
)

func TestTelegramBotLost(t *testing.T) {
	for msg, want := range map[string]bool{
		"Bad Request: Bot is not a member of the channel chat":             true,
		"Forbidden: bot was kicked from the supergroup chat":               true,
		"Bad Request: not enough rights to send text messages to the chat": true,
		"Bad Request: chat not found":                                      true,
		"Bad Request: message is too long":                                 false,
		"Bad Request: can't parse entities":                                false,
	} {
		if got := telegramBotLost(msg); got != want {
			t.Errorf("telegramBotLost(%q) = %v, want %v", msg, got, want)
		}
	}
}

type fakeTelegramChats struct {
	set     []string
	cleared []string
}

func (f *fakeTelegramChats) SetTelegramChat(context.Context, string, string, string) (bool, error) {
	return true, nil
}

func (f *fakeTelegramChats) SetPublishIssue(_ context.Context, id, issue string, _ time.Time) (bool, error) {
	f.set = append(f.set, id+"|"+issue)
	return true, nil
}

func (f *fakeTelegramChats) ClearPublishIssue(_ context.Context, id string) error {
	f.cleared = append(f.cleared, id)
	return nil
}

func (*fakeTelegramChats) RememberChat(context.Context, string, string, string) error { return nil }
func (*fakeTelegramChats) ApplyPendingChats(context.Context) error                    { return nil }

func TestNoteTelegramOutcomes(t *testing.T) {
	chats := &fakeTelegramChats{}
	d := ZernioDeps{TelegramChats: chats}
	d.noteTelegramOutcomes(t.Context(), []zernio.PlatformOutcome{
		{Platform: "telegram", AccountID: "acc-1", Status: "failed", ErrorMessage: "Bot is not a member of the channel"},
		{Platform: "telegram", Status: "failed", ErrorMessage: "message is too long"},
		{Platform: "linkedin", AccountID: "li-1", Status: "failed", ErrorMessage: "chat not found"},
	}, false, "fallback")
	if len(chats.set) != 1 || chats.set[0] != "acc-1|"+models.PublishIssueBotNotAdmin {
		t.Fatalf("set = %v", chats.set)
	}
	d.noteTelegramOutcomes(t.Context(), []zernio.PlatformOutcome{{Platform: "telegram", Status: "published"}}, true, "acc-1")
	if len(chats.cleared) != 1 || chats.cleared[0] != "acc-1" {
		t.Fatalf("cleared = %v", chats.cleared)
	}
}

func TestTelegramData(t *testing.T) {
	var data zernio.PlatformSpecificData
	telegramData(&data, nil)
	if data.ParseMode != "HTML" || data.DisableWebPagePreview || data.DisableNotification || data.MessageThreadID != 0 {
		t.Fatalf("defaults = %+v", data)
	}
	off := false
	telegramData(&data, &models.PlatformOptions{DisableNotification: true, LinkPreview: &off, ProtectContent: true, MessageThreadID: 31})
	if !data.DisableWebPagePreview || !data.DisableNotification || !data.ProtectContent || data.MessageThreadID != 31 {
		t.Fatalf("options = %+v", data)
	}
}

func TestAccountStageTelegram(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Hour)
	expired := zernio.AccountHealth{Status: "error", TokenExpiresAt: &past}
	if got := accountStage(expired, models.SocialAccount{Platform: "telegram"}, now, 7); got != "" {
		t.Fatalf("telegram without an issue = %q, want none: it has no token", got)
	}
	issue := models.SocialAccount{Platform: "telegram", PublishIssue: models.PublishIssueBotNotAdmin}
	if got := accountStage(zernio.AccountHealth{Status: "healthy"}, issue, now, 7); got == "" {
		t.Fatal("telegram with a publish issue needs action")
	}
	if got := accountStage(expired, models.SocialAccount{Platform: "linkedin"}, now, 7); got == "" {
		t.Fatal("other networks keep token health")
	}
}
