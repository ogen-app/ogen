package handlers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/infra/publishers/zernio"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

type healthCheckCall struct {
	tenantID, profileID string
	at                  time.Time
}

type fakeHealthChecks struct {
	calls []healthCheckCall
	err   error
}

func (f *fakeHealthChecks) EnqueueConnectionHealthCheck(_ context.Context, tenantID, profileID string, at time.Time) error {
	f.calls = append(f.calls, healthCheckCall{tenantID, profileID, at})
	return f.err
}

type mapSettings map[string]string

func (m mapSettings) Get(_ context.Context, key string) (string, bool, error) {
	v, ok := m[key]
	return v, ok, nil
}
func (m mapSettings) Set(_ context.Context, key, value string) error { m[key] = value; return nil }
func (m mapSettings) Delete(_ context.Context, key string) error     { delete(m, key); return nil }

func TestFinalizeConnectQueuesHealthCheck(t *testing.T) {
	checks := &fakeHealthChecks{}
	h := &ZernioHandler{
		integ:        zernio.NewIntegration(nil),
		settings:     mapSettings{zernio.SettingProfileID: "p1"},
		healthChecks: checks,
	}
	before := time.Now()
	h.finalizeConnect(tenantctx.With(t.Context(), "t1"))

	if len(checks.calls) != 1 {
		t.Fatalf("health checks queued = %d, want 1", len(checks.calls))
	}
	c := checks.calls[0]
	if c.tenantID != "t1" || c.profileID != "p1" {
		t.Errorf("queued for %q/%q, want t1/p1", c.tenantID, c.profileID)
	}
	// Late enough for the sync to have mirrored a new or revived account.
	if c.at.Before(before.Add(healthCheckDelay)) {
		t.Errorf("runs at %v, want no sooner than %v after the connect", c.at, healthCheckDelay)
	}
}

func TestFinalizeConnectSkipsHealthCheck(t *testing.T) {
	t.Run("no profile yet", func(t *testing.T) {
		checks := &fakeHealthChecks{}
		h := &ZernioHandler{integ: zernio.NewIntegration(nil), settings: mapSettings{}, healthChecks: checks}
		h.finalizeConnect(tenantctx.With(t.Context(), "t1"))
		if len(checks.calls) != 0 {
			t.Errorf("queued %d checks without a profile", len(checks.calls))
		}
	})
	t.Run("no tenant", func(t *testing.T) {
		checks := &fakeHealthChecks{}
		h := &ZernioHandler{integ: zernio.NewIntegration(nil), settings: mapSettings{zernio.SettingProfileID: "p1"}, healthChecks: checks}
		h.finalizeConnect(t.Context())
		if len(checks.calls) != 0 {
			t.Errorf("queued %d checks without a tenant", len(checks.calls))
		}
	})
	t.Run("unwired", func(t *testing.T) {
		h := &ZernioHandler{integ: zernio.NewIntegration(nil), settings: mapSettings{zernio.SettingProfileID: "p1"}}
		h.finalizeConnect(tenantctx.With(t.Context(), "t1")) // must not panic
	})
}

func TestFinalizeConnectSurvivesAFailedQueue(t *testing.T) {
	checks := &fakeHealthChecks{err: errors.New("outbox down")}
	h := &ZernioHandler{integ: zernio.NewIntegration(nil), settings: mapSettings{zernio.SettingProfileID: "p1"}, healthChecks: checks}
	h.finalizeConnect(tenantctx.With(t.Context(), "t1"))
	if len(checks.calls) != 1 {
		t.Fatalf("health checks tried = %d, want 1", len(checks.calls))
	}
	if h.integ.FastTenants(time.Now())[0] != "t1" {
		t.Error("the connect's fast sync window was lost")
	}
}
