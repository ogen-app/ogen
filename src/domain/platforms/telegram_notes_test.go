package platforms

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func TestTelegramNotes(t *testing.T) {
	cases := []struct {
		content, chatType string
		want              []string
	}{
		{"Plain update", models.ChatTypeChannel, nil},
		{"Plain update", models.ChatTypeGroup, []string{NoteTelegramBotSender}},
		{"## Heading", "", []string{NoteTelegramFormattingDowngraded}},
		{"- item", models.ChatTypeSupergroup, []string{NoteTelegramBotSender, NoteTelegramFormattingDowngraded}},
		{"one\n\n***\n\ntwo", models.ChatTypeChannel, []string{NoteTelegramFormattingDowngraded}},
		{"```\n- not a list\n```", models.ChatTypeChannel, nil},
	}
	for _, tc := range cases {
		if got := TelegramNotes(tc.content, tc.chatType); !slices.Equal(got, tc.want) {
			t.Errorf("TelegramNotes(%q, %q) = %v, want %v", tc.content, tc.chatType, got, tc.want)
		}
	}
}

func TestTelegramUnpublishUntil(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	if got := TelegramUnpublishUntil(&recent, now); got == nil || !got.Equal(recent.Add(48*time.Hour)) {
		t.Fatalf("recent = %v", got)
	}
	old := now.Add(-48 * time.Hour)
	if got := TelegramUnpublishUntil(&old, now); got != nil {
		t.Fatalf("48h old = %v, want nil", got)
	}
	if TelegramUnpublishUntil(nil, now) != nil {
		t.Fatal("unpublished post has no window")
	}
}

func TestValidateOptions(t *testing.T) {
	topic := &models.PlatformOptions{MessageThreadID: 12}
	silent := &models.PlatformOptions{DisableNotification: true}
	cases := []struct {
		zernioID, chatType string
		opts               *models.PlatformOptions
		want               error
	}{
		{"linkedin", "", nil, nil},
		{"linkedin", "", &models.PlatformOptions{}, nil},
		{"linkedin", "", silent, ErrOptionUnsupported},
		{ZernioTelegram, models.ChatTypeChannel, silent, nil},
		{ZernioTelegram, models.ChatTypeSupergroup, topic, nil},
		{ZernioTelegram, "", topic, nil},
		{ZernioTelegram, models.ChatTypeChannel, topic, ErrTopicNeedsGroup},
		{ZernioTelegram, "", &models.PlatformOptions{MessageThreadID: -1}, ErrOptionUnsupported},
	}
	for _, tc := range cases {
		if err := ValidateOptions(tc.zernioID, tc.chatType, tc.opts); !errors.Is(err, tc.want) {
			t.Errorf("ValidateOptions(%s, %q, %+v) = %v, want %v", tc.zernioID, tc.chatType, tc.opts, err, tc.want)
		}
	}
}

func TestTelegramCaptionLimit(t *testing.T) {
	p := &models.Platform{ID: "tg", Name: "Telegram", ZernioID: ZernioTelegram,
		TextConstraints: models.TextConstraints{MaxContentChars: 4096, PerPostType: map[string]int{"image-post": 10}}}
	// 10 visible characters: the link counts its text, not its URL.
	ok := &models.Post{PlatformPostType: "image-post", Content: "**[ten chars!](https://example.com/a/very/long/path)**"}
	if errs := checkCharLimits(ok, p, PostTypeRule{}, nil); len(errs) != 0 {
		t.Fatalf("errs = %+v, want none", errs)
	}
	over := &models.Post{PlatformPostType: "image-post", Content: "eleven char"}
	if errs := checkCharLimits(over, p, PostTypeRule{}, nil); len(errs) != 1 || errs[0].Rule != RuleMaxContentChars {
		t.Fatalf("errs = %+v, want max_content_chars", errs)
	}
}
