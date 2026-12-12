package zernio

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/vendors"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/kernel/usage"
)

// SyncIntervalFloor is the hard lower bound the worker enforces in
// code regardless of the configured ZERNIO_SYNC_INTERVAL — a runaway
// env value can't melt Zernio's API.
const SyncIntervalFloor = 10 * time.Second

// fastSyncIntervalFloor is the hard lower bound for the adaptive fast
// cadence that activates after a connect-link issuance.
const fastSyncIntervalFloor = 5 * time.Second

// rateLimitBackoffCap caps the doubled interval after a 429 from
// Zernio (per the ticket: "double the next interval, capped at 5 min").
const rateLimitBackoffCap = 5 * time.Minute

// SyncStatusOK / SyncStatusError are the documented values written
// to the zernio.last_sync_status setting.
const (
	SyncStatusOK    = "ok"
	syncErrorPrefix = "error: "
)

// EventTopicSync is the event topic for sync-wide events (success /
// failure). Per-account events use a per-id topic — see eventTopicForAccount.
const EventTopicSync = "zernio:sync"

// EventTypeAttached / EventTypeAttachFailed / EventTypeUpdated /
// EventTypeDisconnected / EventTypeRevived are the eventhub event
// types published per account. The names align with ReconcileChange
// values plus the explicit "attach_failed" signal the ticket asks
// for on persistence failure.
const (
	EventTypeAttached     = "zernio.account.attached"
	EventTypeAttachFailed = "zernio.account.attach_failed"
	EventTypeUpdated      = "zernio.account.updated"
	EventTypeDisconnected = "zernio.account.disconnected"
	EventTypeRevived      = "zernio.account.revived"
	EventTypeSyncOK       = "zernio.sync.ok"
	EventTypeSyncFailed   = "zernio.sync.failed"
)

// Worker periodically reconciles Zernio's view of accounts against
// the local social_accounts table. Started by the host once at boot
// and stopped via Stop(). The loop:
//
//  1. Wait until the integration is in StateOK and a profile_id is
//     known (bootstrap may still be in flight).
//  2. Tick: list remote → list local → reconcile → ApplyPlan →
//     publish per-change events → write last_sync_at / last_sync_status.
//  3. Compute next interval honouring (a) ZernioSyncInterval, (b)
//     the fast-cadence window from BumpFastUntil, (c) rate-limit
//     backoff, (d) the SyncIntervalFloor hard cap.
//
// Errors are non-fatal except 401 from Zernio, which transitions the
// integration to StateDisabled and exits the loop until restart or an
// admin /profile/repair.
type Worker struct {
	integ        *Integration
	accounts     repository.SocialAccountRepository
	settings     SettingsStore
	hub          eventhub.Hub
	bootstrapper *Bootstrapper
	recorder     *usage.Recorder // account_connect events; nil = no-op

	// tenantsWithProfile lists the tenant ids that have a Zernio profile
	// configured; the sweep runs one tick per returned tenant. It is
	// invoked under a system context so it can read across tenants.
	tenantsWithProfile func(context.Context) ([]string, error)

	interval     time.Duration
	fastInterval time.Duration

	trigger chan struct{}
	done    chan struct{}

	// sweepLock, when set, must be held for a sweep to run, so only one
	// replica sweeps at a time. ok=false skips the sweep.
	sweepLock func(context.Context) (release func(), ok bool)
	// afterApply runs after a tick has saved the tenant's accounts.
	afterApply func(context.Context) error

	// lastFull is when the last sweep over every tenant ran. Read and written
	// only by the Run goroutine.
	lastFull time.Time

	// rateLimitUntil is set by tick() when Zernio returns 429; the
	// next iteration sleeps until at least this instant.
	rlMu           sync.Mutex
	rateLimitUntil time.Time

	// avatars copies the tenant's new account pictures after each sync; nil
	// copies none. Set before Run.
	avatars AvatarCopier

	// profileRefreshed records, per tenant, when the profile meta was last
	// re-read from Zernio (see refreshProfileMeta).
	profileMu        sync.Mutex
	profileRefreshed map[string]time.Time
}

const (
	// syncParallelism caps how many tenants one sweep syncs at once.
	syncParallelism = 4
	// avatarCopyBudget caps the account-picture copies one tick makes, so a
	// slow download never holds the sweep; the rest wait for the next tick.
	avatarCopyBudget = 45 * time.Second
	// profileRefreshEvery bounds how often a tenant's profile meta is re-read;
	// it changes only when the profile is renamed.
	profileRefreshEvery = time.Hour
)

// SetSweepLock makes every sweep run only while lock is held (for example a
// Postgres advisory lock), so replicas don't each sweep every tenant. A nil
// lock (the default) always sweeps.
func (w *Worker) SetSweepLock(lock func(context.Context) (release func(), ok bool)) {
	w.sweepLock = lock
}

// AvatarCopier copies the pictures of the accounts of the tenant in ctx whose
// current link has no copy yet. *avatarcopy.Service implements it.
type AvatarCopier interface {
	CopyPending(ctx context.Context) error
}

// SetAfterApply runs fn after every tick has saved the tenant's accounts,
// with the tenant in ctx: it copies the Telegram chat a connect reported onto
// the account the tick just mirrored. A failure is logged, never the tick's.
// Call before Run.
func (w *Worker) SetAfterApply(fn func(context.Context) error) {
	w.afterApply = fn
}

// SetAvatarCopier makes every sync tick copy the tenant's new account
// pictures once the accounts are saved: right after a connect the platform's
// link is fresh, and it expires soon after. Call before Run.
func (w *Worker) SetAvatarCopier(c AvatarCopier) {
	w.avatars = c
}

func NewWorker(
	integ *Integration,
	accounts repository.SocialAccountRepository,
	settings SettingsStore,
	hub eventhub.Hub,
	bootstrapper *Bootstrapper,
	recorder *usage.Recorder,
	interval, fastInterval time.Duration,
	tenantsWithProfile func(context.Context) ([]string, error),
) *Worker {
	if interval < SyncIntervalFloor {
		interval = SyncIntervalFloor
	}
	if fastInterval < fastSyncIntervalFloor {
		fastInterval = fastSyncIntervalFloor
	}
	return &Worker{
		integ:              integ,
		accounts:           accounts,
		settings:           settings,
		hub:                hub,
		bootstrapper:       bootstrapper,
		recorder:           recorder,
		tenantsWithProfile: tenantsWithProfile,
		interval:           interval,
		fastInterval:       fastInterval,
		trigger:            make(chan struct{}, 1),
		done:               make(chan struct{}),
		profileRefreshed:   map[string]time.Time{},
	}
}

// Run blocks until ctx is cancelled, ticking on the configured
// cadence. Safe to call from a goroutine.
func (w *Worker) Run(ctx context.Context) {
	defer close(w.done)
	slog.InfoContext(ctx, "sync worker started",
		logging.AttrComponent, "zernio.worker",
		"interval", w.interval,
		"fast_interval", w.fastInterval)
	// The first sweep, and one after every trigger, covers every tenant.
	full := true
	for {
		select {
		case <-ctx.Done():
			slog.InfoContext(ctx, "sync worker stopped",
				logging.AttrComponent, "zernio.worker")
			return
		default:
		}

		if !w.shouldTick() {
			// Bootstrap not done yet, or integration disabled — wait
			// out one full interval before checking again.
			ok, triggered := w.sleep(ctx, w.interval)
			if !ok {
				return
			}
			full = full || triggered
			continue
		}

		// Between full sweeps on the regular interval, the fast cadence syncs
		// only the tenants with a connect in flight.
		full = full || time.Since(w.lastFull) >= w.interval
		if err := w.sweep(ctx, full); err != nil {
			if IsStatus(err, http.StatusUnauthorized) {
				slog.WarnContext(ctx, "401 from zernio; disabling integration",
					logging.AttrComponent, "zernio.worker")
				w.integ.SetState(StateDisabled)
				return
			}
			slog.ErrorContext(ctx, "sync sweep failed",
				logging.AttrComponent, "zernio.worker",
				logging.AttrError, err)
		}

		ok, triggered := w.sleep(ctx, w.nextInterval())
		if !ok {
			return
		}
		full = triggered
	}
}

// Done returns a channel closed when Run returns. Used by the host's
// shutdown hook to wait up to 2s for a graceful exit.
func (w *Worker) Done() <-chan struct{} { return w.done }

// TriggerNow asks the worker to run a tick at its earliest opportunity.
// Multiple calls coalesce — the channel is size 1 and a non-blocking
// send is dropped when one is already pending.
func (w *Worker) TriggerNow() {
	select {
	case w.trigger <- struct{}{}:
	default:
	}
}

// shouldTick reports whether a tick is worth attempting now. Avoids
// spamming Zernio when bootstrap hasn't populated a profile ID yet.
func (w *Worker) shouldTick() bool {
	if !w.integ.Enabled() || w.integ.State() == StateDisabled {
		return false
	}
	if w.rateLimited(time.Now()) {
		return false
	}
	// Per-tenant profile presence is decided per sweep by tenantsWithProfile;
	// the sweep simply no-ops when no tenant has a profile.
	return true
}

// sweep runs one reconciliation tick per tenant with a Zernio profile — all of
// them when full, otherwise only those inside a fast-polling window — up to
// syncParallelism at a time, each scoped to its tenant. The enumeration is
// cross-tenant (system context); each tick runs under tenantctx.With so account
// upserts, last_sync_* settings, and SSE events land in the right tenant. A 401
// propagates (the shared key is bad → disable instance-wide); a 429 sets the
// shared rate-limit backoff inside tick and the remaining tenants wait for the
// next sweep. With a sweep lock set, a sweep another replica holds is skipped.
func (w *Worker) sweep(ctx context.Context, full bool) error {
	if w.sweepLock != nil {
		release, ok := w.sweepLock(ctx)
		if !ok {
			return nil
		}
		defer release()
	}
	tenants, err := w.tenantsWithProfile(tenantctx.WithSystem(ctx))
	if err != nil {
		return fmt.Errorf("list tenants with zernio profile: %w", err)
	}
	now := time.Now()
	if full {
		w.lastFull = now
	} else {
		fast := w.integ.FastTenants(now)
		tenants = slices.DeleteFunc(tenants, func(tid string) bool { return !slices.Contains(fast, tid) })
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(syncParallelism)
	for _, tid := range tenants {
		g.Go(func() (err error) {
			// The tick runs off the worker's goroutine: a panic on one
			// tenant's data is logged and skipped rather than crashing the process.
			defer func() {
				if r := recover(); r != nil {
					slog.ErrorContext(ctx, "sync tenant panicked",
						logging.AttrComponent, "zernio.worker",
						"tenant_id", tid,
						logging.AttrError, fmt.Errorf("%v", r),
						"stack", string(debug.Stack()))
					err = nil
				}
			}()
			if gctx.Err() != nil || w.rateLimited(time.Now()) {
				return nil // cancelled, or rate-limited earlier this sweep — next sweep retries
			}
			if err := w.tick(tenantctx.With(gctx, tid)); err != nil {
				if IsStatus(err, http.StatusUnauthorized) {
					return err // bad shared key — disable instance-wide
				}
				slog.ErrorContext(ctx, "sync tenant failed",
					logging.AttrComponent, "zernio.worker",
					"tenant_id", tid,
					logging.AttrError, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// SyncOnce runs a single sync sweep over every tenant synchronously and
// returns. Used by tests and available for a synchronous trigger path.
func (w *Worker) SyncOnce(ctx context.Context) error {
	return w.sweep(ctx, true)
}

func (w *Worker) rateLimited(now time.Time) bool {
	w.rlMu.Lock()
	defer w.rlMu.Unlock()
	return now.Before(w.rateLimitUntil)
}

// nextInterval returns the delay before the next tick, honouring fast
// cadence and any active rate-limit backoff. The floor still applies.
func (w *Worker) nextInterval() time.Duration {
	now := time.Now()
	w.rlMu.Lock()
	rl := w.rateLimitUntil
	w.rlMu.Unlock()
	if rl.After(now) {
		return rl.Sub(now)
	}
	d := w.interval
	if len(w.integ.FastTenants(now)) > 0 {
		d = w.fastInterval
	}
	if d < SyncIntervalFloor {
		// Fast interval is allowed below SyncIntervalFloor (it has
		// its own 5s floor enforced at construction); only the
		// regular interval is bounded by SyncIntervalFloor.
		if d < fastSyncIntervalFloor {
			d = fastSyncIntervalFloor
		}
	}
	return d
}

// sleep blocks for d. ok is false when ctx fires (so the caller can exit
// promptly); triggered reports that TriggerNow cut the wait short.
func (w *Worker) sleep(ctx context.Context, d time.Duration) (ok, triggered bool) {
	if d <= 0 {
		return true, false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false, false
	case <-t.C:
		return true, false
	case <-w.trigger:
		return true, true
	}
}

// tick executes one reconciliation pass. Returns the underlying error
// so the loop can react to 401 vs 429 vs everything else.
//
// Log lines use the documented zernio.* key=value fields so a future
// structured-logging migration can ingest them without a regex pass.
func (w *Worker) tick(ctx context.Context) error {
	tickStart := time.Now()

	profileID, _, err := w.settings.Get(ctx, SettingProfileID)
	if err != nil {
		w.recordSyncStatus(ctx, err)
		return err
	}
	if profileID == "" {
		return nil // this tenant has no profile (raced with deletion) — nothing to sync
	}

	remote, err := w.integ.Client.ListAccounts(ctx, profileID)
	if err != nil {
		if IsStatus(err, http.StatusTooManyRequests) {
			w.handleRateLimit()
		}
		w.recordSyncStatus(ctx, err)
		w.publishSyncEvent(ctx, EventTypeSyncFailed, fmt.Sprintf("list_accounts: %v", err))
		slog.ErrorContext(ctx, "sync failed",
			logging.AttrComponent, "zernio.worker",
			"profile_id", profileID,
			"sync_tick_ms", time.Since(tickStart).Milliseconds(),
			logging.AttrError, err)
		return err
	}

	// A successful authenticated list is positive proof the shared key and this
	// tenant's profile both work, so clear any stale app-wide StateDegraded (the
	// warmup Ping only re-runs on a key change, and the lazy connect-link
	// bootstrap only re-runs for a tenant with no profile — so without this a
	// transient boot-time Ping failure would strand the instance in degraded for
	// the life of the process). PromoteOK is a no-op unless degraded, so it never
	// resurrects a disabled (401) integration.
	if w.integ.PromoteOK() {
		slog.InfoContext(ctx, "sync recovered; integration promoted degraded to ok",
			logging.AttrComponent, "zernio.worker",
			"profile_id", profileID)
	}

	local, err := w.accounts.ListAll(ctx, profileID)
	if err != nil {
		w.recordSyncStatus(ctx, err)
		return err
	}

	now := time.Now().UTC()
	plan := Reconcile(remote, local, profileID, now)

	foreign, err := w.accounts.ApplyPlan(ctx, plan.Upserts, plan.SoftDeleteIDs, now)
	if err != nil {
		w.recordSyncStatus(ctx, err)
		for _, ch := range plan.Changes {
			if ch.Change == ChangeAttached {
				w.publishAccountEvent(ctx, EventTypeAttachFailed, ch.Account, fmt.Sprintf("apply_plan: %v", err))
			}
		}
		slog.ErrorContext(ctx, "sync failed",
			logging.AttrComponent, "zernio.worker",
			"profile_id", profileID,
			"sync_tick_ms", time.Since(tickStart).Milliseconds(),
			logging.AttrError, err)
		return err
	}

	added, updated, removed := w.announceChanges(ctx, profileID, plan.Changes, foreign)

	if w.afterApply != nil {
		if err := w.afterApply(ctx); err != nil {
			slog.WarnContext(ctx, "after-sync step failed",
				logging.AttrComponent, "zernio.worker",
				"profile_id", profileID,
				logging.AttrError, err)
		}
	}
	w.refreshProfileMeta(ctx, profileID)
	w.copyAvatars(ctx)

	w.recordSyncStatus(ctx, nil)
	w.publishSyncEvent(ctx, EventTypeSyncOK, fmt.Sprintf("upserts=%d soft_deletes=%d", len(plan.Upserts), len(plan.SoftDeleteIDs)))
	slog.InfoContext(ctx, "sync ok",
		logging.AttrComponent, "zernio.worker",
		"profile_id", profileID,
		"sync_tick_ms", time.Since(tickStart).Milliseconds(),
		"accounts_added", added,
		"accounts_updated", updated,
		"accounts_removed", removed)
	return nil
}

// announceChanges publishes an event per applied change, records usage for
// new connections, and returns the added/updated/removed counts. An account
// in foreign was not written because another tenant owns its row, so it is
// reported as a failed attach and counts as neither added nor connected.
func (w *Worker) announceChanges(ctx context.Context, profileID string, changes []AccountChange, foreign []string) (added, updated, removed int) {
	for _, ch := range changes {
		if slices.Contains(foreign, ch.Account.ID) {
			w.publishAccountEvent(ctx, EventTypeAttachFailed, ch.Account, "account_in_other_workspace")
			slog.WarnContext(ctx, "account belongs to another workspace",
				logging.AttrComponent, "zernio.worker",
				"profile_id", profileID,
				"platform", ch.Account.Platform,
				"account_id", ch.Account.ID)
			continue
		}
		switch ch.Change {
		case ChangeAttached:
			added++
			w.publishAccountEvent(ctx, EventTypeAttached, ch.Account, "")
			w.recordAccountConnect(ctx, ch.Account)
			slog.InfoContext(ctx, "account attached",
				logging.AttrComponent, "zernio.worker",
				"profile_id", profileID,
				"platform", ch.Account.Platform,
				"account_id", ch.Account.ID)
		case ChangeUpdated:
			updated++
			w.publishAccountEvent(ctx, EventTypeUpdated, ch.Account, "")
		case ChangeDisconnected:
			removed++
			w.publishAccountEvent(ctx, EventTypeDisconnected, ch.Account, "")
			slog.InfoContext(ctx, "account disconnected",
				logging.AttrComponent, "zernio.worker",
				"profile_id", profileID,
				"platform", ch.Account.Platform,
				"account_id", ch.Account.ID)
		case ChangeRevived:
			added++
			w.publishAccountEvent(ctx, EventTypeRevived, ch.Account, "")
			w.recordAccountConnect(ctx, ch.Account)
		}
	}
	return added, updated, removed
}

// copyAvatars copies the tenant's new account pictures within
// avatarCopyBudget. A failure is logged; it never fails the tick.
func (w *Worker) copyAvatars(ctx context.Context) {
	if w.avatars == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, avatarCopyBudget)
	defer cancel()
	if err := w.avatars.CopyPending(ctx); err != nil {
		slog.WarnContext(ctx, "account picture copies skipped",
			logging.AttrComponent, "zernio.worker",
			logging.AttrError, err)
	}
}

// handleRateLimit doubles the next interval, capped at the documented 5m.
func (w *Worker) handleRateLimit() {
	delay := min(w.interval*2, rateLimitBackoffCap)
	w.rlMu.Lock()
	w.rateLimitUntil = time.Now().Add(delay)
	w.rlMu.Unlock()
	slog.Warn("rate-limited; backing off",
		logging.AttrComponent, "zernio.worker",
		"backoff", delay)
}

// recordSyncStatus writes the documented last_sync_at / last_sync_status
// settings. Errors here are logged but not propagated — a status-write
// failure shouldn't suppress the underlying tick error.
func (w *Worker) recordSyncStatus(ctx context.Context, syncErr error) {
	now := time.Now().UTC().Format(time.RFC3339)
	w.setSetting(ctx, SettingLastSyncAt, now)
	status := SyncStatusOK
	if syncErr != nil {
		status = syncErrorPrefix + truncate(syncErr.Error(), 200)
	}
	w.setSettingIfChanged(ctx, SettingLastSyncStatus, status)
}

// setSetting writes one setting, logging (not returning) a failure.
func (w *Worker) setSetting(ctx context.Context, key, value string) {
	if err := w.settings.Set(ctx, key, value); err != nil {
		slog.WarnContext(ctx, "write setting failed",
			logging.AttrComponent, "zernio.worker",
			"setting", key,
			logging.AttrError, err)
	}
}

// setSettingIfChanged skips the write when the stored value already matches,
// so a steady sync does not rewrite the same rows every interval.
func (w *Worker) setSettingIfChanged(ctx context.Context, key, value string) {
	if cur, found, err := w.settings.Get(ctx, key); err == nil && found && cur == value {
		return
	}
	w.setSetting(ctx, key, value)
}

// refreshProfileMeta re-reads the profile from Zernio and updates the
// settings cache, at most once per profileRefreshEvery per tenant (the profile
// changes only when renamed). Best-effort: failure is logged and swallowed.
func (w *Worker) refreshProfileMeta(ctx context.Context, profileID string) {
	tid, _ := tenantctx.From(ctx)
	w.profileMu.Lock()
	last, seen := w.profileRefreshed[tid]
	w.profileMu.Unlock()
	if seen && time.Since(last) < profileRefreshEvery {
		return
	}
	profile, err := w.integ.Client.GetProfile(ctx, profileID)
	if err != nil {
		slog.WarnContext(ctx, "refresh profile meta failed",
			logging.AttrComponent, "zernio.worker",
			logging.AttrError, err)
		return
	}
	raw := profile.Raw
	if len(raw) == 0 {
		var mErr error
		if raw, mErr = json.Marshal(profile); mErr != nil {
			slog.WarnContext(ctx, "marshal profile meta failed",
				logging.AttrComponent, "zernio.worker",
				logging.AttrError, mErr)
			return
		}
	}
	w.setSettingIfChanged(ctx, SettingProfileMeta, string(raw))
	w.setSettingIfChanged(ctx, SettingProfileName, profile.Name)
	w.profileMu.Lock()
	w.profileRefreshed[tid] = time.Now()
	w.profileMu.Unlock()
}

// recordAccountConnect emits a CON-86 account_connect usage event when a social
// account is attached or revived — the "Zernio platform (social account) added"
// event. Count-only (the connect itself isn't billed) but tracked with the
// platform + social_account_id dimensions. The tick ctx is tenant-scoped; a nil
// recorder is a no-op.
func (w *Worker) recordAccountConnect(ctx context.Context, account models.SocialAccount) {
	w.recorder.Record(ctx, VendorZernio, "zernio_sync", vendors.MeterEvent{
		Model:           account.Platform,
		Operation:       OpAccountConnect,
		Usage:           vendors.Usage{vendors.KindAccount: 1},
		Platform:        account.Platform,
		SocialAccountID: account.ID,
	})
}

// PublishAccountDisconnected fires the account.disconnected eventhub event for
// a user-initiated disconnect, reusing the same topic + payload shape
// the reconciler emits when Zernio drops an account so subscribers can't tell
// the two apart. The ctx must be tenant-scoped (the hub derives TenantID from
// it). Best-effort: publish failures are logged, not returned.
func (w *Worker) PublishAccountDisconnected(ctx context.Context, account models.SocialAccount) {
	w.publishAccountEvent(ctx, EventTypeDisconnected, account, "")
}

// RecordAccountDisconnect emits a CON-133 account_disconnect usage event,
// mirroring recordAccountConnect: count-only, dimensioned by platform +
// social_account_id. The ctx must be tenant-scoped; a nil recorder is a no-op.
func (w *Worker) RecordAccountDisconnect(ctx context.Context, account models.SocialAccount) {
	w.recorder.Record(ctx, VendorZernio, "zernio_sync", vendors.MeterEvent{
		Model:           account.Platform,
		Operation:       OpAccountDisconnect,
		Usage:           vendors.Usage{vendors.KindAccount: 1},
		Platform:        account.Platform,
		SocialAccountID: account.ID,
	})
}

// publishAccountEvent fires an eventhub event for one account change.
// Topic shape matches the in-tree convention (entity:<kind>:<id>).
func (w *Worker) publishAccountEvent(ctx context.Context, eventType string, account models.SocialAccount, errMsg string) {
	topic := fmt.Sprintf("entity:zernio_account:%s", account.ID)
	payload := map[string]any{
		"id":          account.ID,
		"platform":    account.Platform,
		"username":    account.Username,
		"displayName": account.DisplayName,
		"isActive":    account.IsActive,
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	// Scope the event to the tenant being synced via the context, not the
	// account: newly attached/updated accounts are projected from the Zernio
	// API and carry no tenant_id yet (it's stamped on DB write). The hub
	// derives TenantID from the scoped ctx — same as publishSyncEvent — so
	// event scoping stays independent of repository stamping.
	if err := w.hub.Publish(ctx, eventhub.Event{
		Topic:   topic,
		Type:    eventType,
		Payload: payload,
	}); err != nil {
		slog.WarnContext(ctx, "publish event failed",
			logging.AttrComponent, "zernio.worker",
			"event_type", eventType,
			logging.AttrError, err)
	}
}

// publishSyncEvent fires the broad sync.ok / sync.failed signal.
func (w *Worker) publishSyncEvent(ctx context.Context, eventType, summary string) {
	if err := w.hub.Publish(ctx, eventhub.Event{
		Topic:   EventTopicSync,
		Type:    eventType,
		Payload: map[string]any{"summary": summary},
	}); err != nil {
		slog.WarnContext(ctx, "publish event failed",
			logging.AttrComponent, "zernio.worker",
			"event_type", eventType,
			logging.AttrError, err)
	}
}

// truncate caps s at n characters with an ellipsis when needed. Used
// to keep last_sync_status from blowing up the settings row.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
