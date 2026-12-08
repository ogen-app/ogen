package clone

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/platformaccess"
)

type stubPlatforms struct {
	repository.PlatformRepository
	byID map[string]*models.Platform
}

func (s stubPlatforms) GetByID(_ context.Context, id string) (*models.Platform, error) {
	if p, ok := s.byID[id]; ok {
		return p, nil
	}
	return nil, sql.ErrNoRows
}

type stubGroups struct{}

func (stubGroups) ListByTenant(context.Context, string) ([]models.TenantGroup, error) {
	return nil, nil
}

func TestResolveTargetRefusesHiddenPlatform(t *testing.T) {
	platforms := stubPlatforms{byID: map[string]*models.Platform{
		"li": {ID: "li", Enabled: true, PostTypes: models.PostTypeMap{"text-post": "Text"}},
		"tg": {ID: "tg", Enabled: true, AllowedGroupIDs: models.StringSlice{"internal"}, PostTypes: models.PostTypeMap{"text-post": "Text"}},
	}}
	svc := (&Service{platforms: platforms}).WithAccess(platformaccess.New(stubGroups{}))
	src := &models.Post{PlatformID: "li", PlatformPostType: "text-post"}
	ctx := tenantctx.With(t.Context(), "t1")

	if _, err := svc.resolveTarget(ctx, src, Options{TargetPlatformID: "tg"}); !errors.Is(err, ErrInvalidPlatform) {
		t.Fatalf("clone onto a group-limited platform: err = %v, want ErrInvalidPlatform", err)
	}
	if _, err := svc.resolveTarget(ctx, src, Options{}); err != nil {
		t.Fatalf("same-platform clone: %v", err)
	}
}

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
