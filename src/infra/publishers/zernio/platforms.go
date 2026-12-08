package zernio

import (
	"context"
	"expvar"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// SupportedPlatform describes one publishable platform as the publish/connect
// code sees it. It is projected from a `platforms` row: the DB row is the
// single source of truth, loaded into a process-wide snapshot by InitCatalog.
type SupportedPlatform struct {
	ZernioID string // identifier sent to Zernio (POST body, list filter)
	Label    string // human label for picker UI (platform.name)
	OgenID   string // platform.id (Sqid) — join key for PlatformViews / REST

	// SupportedPostTypes is the subset of Ogen post-type slugs (keys of
	// models.Platform.PostTypes) that Zernio can publish to for this platform.
	SupportedPostTypes []string

	// Enabled is the operator soft on/off switch. Availability surfaces
	// (SupportedPlatforms, LookupSupportedPlatform) hide disabled platforms;
	// resolution lookups (by Sqid / Zernio id) still see them so a post already
	// scheduled to a now-disabled platform resolves its slug and publishes.
	Enabled bool

	// ConnectMode, AnalyticsSupported, LiveEditSupported and AllowedGroupIDs
	// mirror the row's columns of the same names.
	ConnectMode        string
	AnalyticsSupported bool
	LiveEditSupported  bool
	AllowedGroupIDs    []string
}

// VisibleToGroups reports whether the platform is available to a workspace
// in the given tenant groups: enabled, and either open to every workspace or
// limited to a group the workspace is in.
func (sp SupportedPlatform) VisibleToGroups(groupIDs []string) bool {
	row := models.Platform{Enabled: sp.Enabled, AllowedGroupIDs: sp.AllowedGroupIDs}
	return row.VisibleToGroups(groupIDs)
}

// catalog is an immutable snapshot of the platforms table, swapped atomically
// on refresh. Resolution maps (bySqid / byZernio) index every slugged row;
// `enabled` / enabledByZernio index only enabled rows.
type catalog struct {
	all             []SupportedPlatform
	enabled         []SupportedPlatform
	bySqid          map[string]*SupportedPlatform
	byZernio        map[string]*SupportedPlatform
	enabledByZernio map[string]*SupportedPlatform
}

// newCatalog projects platform rows into a snapshot. Rows without a zernio_id
// are skipped for resolution (an operator created the catalog entry but has not
// assigned a slug yet, so it can't publish or be connected).
func newCatalog(rows []models.Platform) *catalog {
	sps := make([]SupportedPlatform, 0, len(rows))
	for _, row := range rows {
		if row.ZernioID == "" {
			continue
		}
		sps = append(sps, SupportedPlatform{
			ZernioID:           row.ZernioID,
			Label:              row.Name,
			OgenID:             row.ID,
			SupportedPostTypes: append([]string(nil), row.SupportedPostTypes...),
			Enabled:            row.Enabled,
			ConnectMode:        row.ConnectMode,
			AnalyticsSupported: row.AnalyticsSupported,
			LiveEditSupported:  row.LiveEditSupported,
			AllowedGroupIDs:    append([]string(nil), row.AllowedGroupIDs...),
		})
	}
	return buildCatalog(sps)
}

// buildCatalog indexes a projected platform set into an immutable snapshot. It
// takes ownership of sps (callers pass a fresh slice). Index maps are built only
// after c.all is final so the pointers stay valid (appending could otherwise
// reallocate the backing array).
func buildCatalog(sps []SupportedPlatform) *catalog {
	c := &catalog{all: sps}
	c.bySqid = make(map[string]*SupportedPlatform, len(c.all))
	c.byZernio = make(map[string]*SupportedPlatform, len(c.all))
	for i := range c.all {
		sp := &c.all[i]
		c.bySqid[sp.OgenID] = sp
		c.byZernio[sp.ZernioID] = sp
		if sp.Enabled {
			c.enabled = append(c.enabled, *sp)
		}
	}
	c.enabledByZernio = make(map[string]*SupportedPlatform, len(c.enabled))
	for i := range c.enabled {
		c.enabledByZernio[c.enabled[i].ZernioID] = &c.enabled[i]
	}
	return c
}

// builtinPlatforms is the fallback catalog: the 6 seed-migration platforms
// with their Sqid ids + Zernio slugs. It is NOT the source of truth — the DB is
// (loaded by InitCatalog at boot). It serves two purposes:
//   - boot / DB-outage resilience: the known platforms still resolve if the
//     initial DB load fails, so the app starts;
//   - tests: packages that exercise the publish/connect lookups without booting
//     server.New (jobs, handlers, usecases) see the known platforms.
//
// Keep it in sync with the seed migration's 6 backfilled rows, plus Pinterest,
// seeded disabled. Operator-added platforms and limit edits only ever live in
// the DB.
func builtinPlatforms() []SupportedPlatform {
	return []SupportedPlatform{
		{ZernioID: "twitter", Label: "X (Twitter)", OgenID: "81mUCmc2xsKd", SupportedPostTypes: []string{"text-post", "image-post", "video", "thread"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "linkedin", Label: "LinkedIn", OgenID: "AXqWG7U2qnpt", SupportedPostTypes: []string{"text-post", "image-post", "carousel", "video", "article"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "facebook", Label: "Facebook", OgenID: "zBU1zqVICGfk", SupportedPostTypes: []string{"text-post", "image-post", "video", "reel", "link-post"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "instagram", Label: "Instagram", OgenID: "rzgpTkARLH0L", SupportedPostTypes: []string{"image-post", "carousel", "reel", "story"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "youtube", Label: "YouTube", OgenID: "8S8bWQTG6qD", SupportedPostTypes: []string{"video", "short"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "threads", Label: "Threads", OgenID: "pQ4yxT3SuE57", SupportedPostTypes: []string{"text-post", "image-post", "carousel", "video", "thread"}, Enabled: true, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
		{ZernioID: "pinterest", Label: "Pinterest", OgenID: "Pn4vK8mWz1Bc", SupportedPostTypes: []string{"image-post", "video"}, ConnectMode: models.ConnectModeOAuth, AnalyticsSupported: true},
	}
}

// catalogRefreshInterval bounds the staleness window after an operator edit
// when PlatformAdminService's explicit RefreshCatalog is not wired (or misses).
const catalogRefreshInterval = 60 * time.Second

var (
	// activeCatalog holds the current snapshot. Reads are lock-free. Starts
	// empty; InitCatalog replaces it from the DB at boot.
	activeCatalog atomic.Pointer[catalog]

	// catalogSource is the row source, set once by InitCatalog at boot (before
	// the refresh goroutine and any gRPC-driven refresh), so plain access is
	// race-free.
	catalogSource CatalogSource

	catalogRefreshOK   = expvar.NewInt("ogen_zernio_catalog_refresh_ok")
	catalogRefreshFail = expvar.NewInt("ogen_zernio_catalog_refresh_fail")
)

func init() {
	// Seed the built-in fallback so lookups work before InitCatalog loads from
	// the DB (and if that load ever fails). Production overwrites this at boot.
	activeCatalog.Store(buildCatalog(builtinPlatforms()))
}

// CatalogSource supplies platform rows to the resolver. Satisfied by
// repository.PlatformRepository (List returns enabled + disabled rows).
type CatalogSource interface {
	List(ctx context.Context) ([]models.Platform, error)
}

// InitCatalog loads the platform catalog from src at boot and starts a periodic
// refresh goroutine bound to ctx. Non-fatal: a failed initial load logs and
// leaves the catalog empty (the ticker retries) so the app still starts —
// consistent with the gRPC server's non-fatal posture. Because
// the row source is mandatory for the whole app, a persistent DB outage is a
// boot failure elsewhere, not here.
func InitCatalog(ctx context.Context, src CatalogSource) {
	if err := LoadCatalog(ctx, src); err != nil {
		slog.ErrorContext(ctx, "initial platform catalog load failed; serving empty catalog until refresh",
			logging.AttrComponent, "zernio.catalog", logging.AttrError, err)
	}
	go func() {
		t := time.NewTicker(catalogRefreshInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := RefreshCatalog(ctx); err != nil {
					slog.WarnContext(ctx, "platform catalog refresh failed; keeping previous snapshot",
						logging.AttrComponent, "zernio.catalog", logging.AttrError, err)
				}
			}
		}
	}()
}

// LoadCatalog sets the row source and loads the snapshot synchronously, without
// starting the background refresh goroutine. InitCatalog builds on it; tests
// (and any caller managing its own refresh) use it to populate the catalog from
// a DB without a lingering goroutine.
func LoadCatalog(ctx context.Context, src CatalogSource) error {
	catalogSource = src
	return RefreshCatalog(ctx)
}

// RefreshCatalog reloads the snapshot now. PlatformAdminService
// calls it after every write so operator edits take effect without waiting for
// the periodic tick. A failed reload keeps the previous snapshot.
func RefreshCatalog(ctx context.Context) error {
	src := catalogSource
	if src == nil {
		return nil
	}
	rows, err := src.List(ctx)
	if err != nil {
		catalogRefreshFail.Add(1)
		return err
	}
	activeCatalog.Store(newCatalog(rows))
	catalogRefreshOK.Add(1)
	return nil
}

// SupportedPlatforms returns a copy of the ENABLED catalog entries. Its callers
// are the connect allowlist listing and the /api/platforms publisher
// enrichment, both of which must hide disabled platforms.
func SupportedPlatforms() []SupportedPlatform {
	c := activeCatalog.Load()
	out := make([]SupportedPlatform, len(c.enabled))
	copy(out, c.enabled)
	// Give each returned entry its own slice so a caller mutating
	// SupportedPostTypes can't corrupt the shared snapshot.
	for i := range out {
		out[i].SupportedPostTypes = append([]string(nil), out[i].SupportedPostTypes...)
	}
	return out
}

// LookupSupportedPlatform returns the ENABLED catalog entry for a Zernio slug,
// or nil. This is the connect/availability gate: a disabled or unknown platform
// returns nil so new connects (zernio.go) and the auto-publish allowlist guard
// reject it.
func LookupSupportedPlatform(zernioID string) *SupportedPlatform {
	c := activeCatalog.Load()
	if sp, ok := c.enabledByZernio[zernioID]; ok {
		cp := *sp
		cp.SupportedPostTypes = append([]string(nil), sp.SupportedPostTypes...)
		return &cp
	}
	return nil
}

// LookupSupportedBySqid resolves a platform by its Sqid (platforms.id) across
// ALL rows — enabled and disabled. The publish path relies on this so a post
// already scheduled to a now-disabled platform still resolves its slug and goes
// out. Returns nil for an unknown Sqid or a row with no slug.
func LookupSupportedBySqid(sqid string) *SupportedPlatform {
	c := activeCatalog.Load()
	if sp, ok := c.bySqid[sqid]; ok {
		cp := *sp
		cp.SupportedPostTypes = append([]string(nil), sp.SupportedPostTypes...)
		return &cp
	}
	return nil
}

// LookupSqidByZernioID resolves a Zernio slug back to the platform Sqid across
// ALL rows (CON-130 convert-to-manual). Returns "" when the slug is unknown.
func LookupSqidByZernioID(zernioID string) string {
	c := activeCatalog.Load()
	if sp, ok := c.byZernio[zernioID]; ok {
		return sp.OgenID
	}
	return ""
}
