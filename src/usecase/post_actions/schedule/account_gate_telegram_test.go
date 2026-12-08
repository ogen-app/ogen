package schedule

import (
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestCheckAccountSelectionTelegram(t *testing.T) {
	ctx := t.Context()
	topic := &models.PlatformOptions{MessageThreadID: 12}

	channel := gateService(map[string][]models.SocialAccount{"p_test": {
		{ID: "tg-1", Platform: "telegram", ChatType: models.ChatTypeChannel},
	}})
	if r := reasonOf(t, channel.checkAccountSelection(ctx, &models.Post{PlatformOptions: topic}, "telegram")); r != "topic_needs_group" {
		t.Fatalf("topic on a channel = %q, want topic_needs_group", r)
	}
	if err := channel.checkAccountSelection(ctx, &models.Post{}, "telegram"); err != nil {
		t.Fatalf("plain post to a channel: %v", err)
	}

	group := gateService(map[string][]models.SocialAccount{"p_test": {
		{ID: "tg-2", Platform: "telegram", ChatType: models.ChatTypeSupergroup},
	}})
	if err := group.checkAccountSelection(ctx, &models.Post{PlatformOptions: topic}, "telegram"); err != nil {
		t.Fatalf("topic on a supergroup: %v", err)
	}

	lost := gateService(map[string][]models.SocialAccount{"p_test": {
		{ID: "tg-3", Platform: "telegram", ChatType: models.ChatTypeChannel, PublishIssue: models.PublishIssueBotNotAdmin},
	}})
	if r := reasonOf(t, lost.checkAccountSelection(ctx, &models.Post{}, "telegram")); r != ReasonTelegramChatUnreachable {
		t.Fatalf("bot removed = %q, want %q", r, ReasonTelegramChatUnreachable)
	}
}
