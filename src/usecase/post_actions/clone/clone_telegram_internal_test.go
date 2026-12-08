package clone

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestBuildCloneTelegramOptions(t *testing.T) {
	src := &models.Post{
		ID: "src", PlatformID: "tg", SocialAccountID: "chat-a", Content: "body",
		PlatformOptions: &models.PlatformOptions{DisableNotification: true, MessageThreadID: 12, MessageThreadName: "Release notes"},
	}
	tg := target{platformID: "tg", platform: &models.Platform{ID: "tg", Name: "Telegram"}}

	sameChat := buildClone(src, tg, DefaultOptions("u", TriggerAPI), "c1", "body", 0, time.Time{})
	if sameChat.SocialAccountID != "" || sameChat.PlatformOptions == nil || sameChat.PlatformOptions.MessageThreadID != 12 {
		t.Fatalf("plain duplicate = account %q, options %+v; want no account and the topic kept", sameChat.SocialAccountID, sameChat.PlatformOptions)
	}

	opts := DefaultOptions("u", TriggerAPI)
	opts.TargetSocialAccountID = "chat-b"
	otherChat := buildClone(src, tg, opts, "c2", "body", 0, time.Time{})
	if otherChat.SocialAccountID != "chat-b" {
		t.Fatalf("account = %q, want chat-b", otherChat.SocialAccountID)
	}
	if o := otherChat.PlatformOptions; o == nil || !o.DisableNotification || o.MessageThreadID != 0 || o.MessageThreadName != "" {
		t.Fatalf("options = %+v, want silent kept and the topic dropped", o)
	}

	li := target{platformID: "li", platform: &models.Platform{ID: "li", Name: "LinkedIn"}}
	if c := buildClone(src, li, DefaultOptions("u", TriggerAPI), "c3", "body", 0, time.Time{}); c.PlatformOptions != nil {
		t.Fatalf("cross-platform options = %+v, want none", c.PlatformOptions)
	}
}
