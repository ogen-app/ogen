package server

import (
	"context"
	"slices"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	platformsv1 "github.com/ogen-app/ogen/gen/platforms/v1"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/pgtest"
)

const telegramSqid = "Tg8bWx2RmQ4c"

func TestValidatePlatformWriteConnectMode(t *testing.T) {
	limits := models.DefaultPlatformGlobalLimits()
	for mode, want := range map[string]codes.Code{
		"":                            codes.OK,
		models.ConnectModeOAuth:       codes.OK,
		models.ConnectModeTelegramBot: codes.OK,
		"app_password":                codes.InvalidArgument,
	} {
		pb := &platformsv1.Platform{
			Name: "Telegram", ZernioId: "telegram",
			Capabilities: &platformsv1.PlatformCapabilities{ConnectMode: mode},
		}
		if got := status.Code(validatePlatformWrite(pb, limits)); got != want {
			t.Errorf("connect_mode %q: code = %v, want %v", mode, got, want)
		}
	}
}

func TestPlatformFromProtoCapabilityDefaults(t *testing.T) {
	m := platformFromProto(&platformsv1.Platform{Name: "X", ZernioId: "twitter"})
	if m.ConnectMode != models.ConnectModeOAuth || !m.AnalyticsSupported || m.LiveEditSupported {
		t.Fatalf("defaults = %q/%v/%v, want oauth/true/false", m.ConnectMode, m.AnalyticsSupported, m.LiveEditSupported)
	}
	if m.AllowedGroupIDs == nil || len(m.AllowedGroupIDs) != 0 {
		t.Fatalf("allowed groups = %#v, want an empty list", m.AllowedGroupIDs)
	}

	m = platformFromProto(&platformsv1.Platform{
		Name: "Telegram", ZernioId: "telegram",
		Capabilities: &platformsv1.PlatformCapabilities{ConnectMode: models.ConnectModeTelegramBot, LiveEditSupported: true},
		Audience:     &platformsv1.PlatformAudience{AllowedGroupIds: []string{"g2", "g1", "g2"}},
	})
	if m.ConnectMode != models.ConnectModeTelegramBot || m.AnalyticsSupported || !m.LiveEditSupported {
		t.Fatalf("capabilities = %q/%v/%v", m.ConnectMode, m.AnalyticsSupported, m.LiveEditSupported)
	}
	if !slices.Equal(m.AllowedGroupIDs, []string{"g1", "g2"}) {
		t.Fatalf("allowed groups = %v, want sorted and unique", m.AllowedGroupIDs)
	}
}

func TestUpdatePlatformKeepsCapabilitiesAndAudience(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	repo := repository.NewPlatformRepository(db)
	svc := newPlatformAdminService(repo, repository.NewPlatformGlobalLimitsRepository(db))

	seeded, err := repo.GetByID(t.Context(), telegramSqid)
	if err != nil {
		t.Fatalf("get telegram: %v", err)
	}
	if seeded.ConnectMode != models.ConnectModeTelegramBot || seeded.AnalyticsSupported || !seeded.LiveEditSupported || seeded.Enabled {
		t.Fatalf("seeded telegram = %q analytics=%v live_edit=%v enabled=%v", seeded.ConnectMode, seeded.AnalyticsSupported, seeded.LiveEditSupported, seeded.Enabled)
	}
	t.Cleanup(func() {
		restore := *seeded
		if err := repo.Update(context.Background(), &restore); err != nil {
			t.Errorf("restore telegram: %v", err)
		}
	})

	update := func(t *testing.T, pb *platformsv1.Platform) *models.Platform {
		t.Helper()
		if _, err := svc.UpdatePlatform(t.Context(), &platformsv1.UpdatePlatformRequest{Platform: pb}); err != nil {
			t.Fatalf("UpdatePlatform: %v", err)
		}
		after, err := repo.GetByID(t.Context(), telegramSqid)
		if err != nil {
			t.Fatalf("get telegram: %v", err)
		}
		return after
	}
	current := func(t *testing.T) *platformsv1.Platform {
		t.Helper()
		p, err := repo.GetByID(t.Context(), telegramSqid)
		if err != nil {
			t.Fatalf("get telegram: %v", err)
		}
		return toPlatformProto(p, nil)
	}

	t.Run("set audience is stored", func(t *testing.T) {
		pb := current(t)
		pb.Audience = &platformsv1.PlatformAudience{AllowedGroupIds: []string{"internal"}}
		if got := update(t, pb); !slices.Equal(got.AllowedGroupIDs, []string{"internal"}) {
			t.Fatalf("allowed groups = %v", got.AllowedGroupIDs)
		}
	})

	t.Run("an older client keeps both", func(t *testing.T) {
		pb := current(t)
		pb.Capabilities = nil
		pb.Audience = nil
		pb.SortOrder = 101
		got := update(t, pb)
		if got.ConnectMode != models.ConnectModeTelegramBot || got.AnalyticsSupported || !got.LiveEditSupported {
			t.Fatalf("capabilities = %q/%v/%v", got.ConnectMode, got.AnalyticsSupported, got.LiveEditSupported)
		}
		if !slices.Equal(got.AllowedGroupIDs, []string{"internal"}) {
			t.Fatalf("allowed groups = %v, want kept", got.AllowedGroupIDs)
		}
	})

	t.Run("an empty audience opens it to every workspace", func(t *testing.T) {
		pb := current(t)
		pb.Audience = &platformsv1.PlatformAudience{}
		if got := update(t, pb); len(got.AllowedGroupIDs) != 0 {
			t.Fatalf("allowed groups = %v, want none", got.AllowedGroupIDs)
		}
	})
}
