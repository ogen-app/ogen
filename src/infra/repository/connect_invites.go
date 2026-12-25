package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// connectInviteClosedAfter is how long a closed link (connected, revoked or
// expired) stays in the owner's default list.
const connectInviteClosedAfter = 30 * 24 * time.Hour

// ConnectInviteRepository persists connect links and their timelines. It is
// not tenant-scoped at the query layer: the public pages find a link by its
// token hash before a tenant is known. Every owner method takes the tenant and
// filters on it.
type ConnectInviteRepository interface {
	// CreateTx inserts a link. TenantID must be set on the model.
	CreateTx(ctx context.Context, db bun.IDB, inv *models.ConnectInvite) error
	// GetByHash returns the link whose token hashes to hash, or sql.ErrNoRows.
	GetByHash(ctx context.Context, hash string) (*models.ConnectInvite, error)
	// Get returns the tenant's link by id, or sql.ErrNoRows.
	Get(ctx context.Context, tenantID, id string) (*models.ConnectInvite, error)
	// List returns the tenant's links, newest first. Without all it leaves out
	// dismissed links and links closed for more than 30 days.
	List(ctx context.Context, tenantID string, all bool, now time.Time) ([]models.ConnectInvite, error)
	// LockRecipientTx holds, until tx ends, the lock every write that can make
	// a link to email for platform usable takes first, so the check for an
	// existing usable link and the write that follows it can't interleave.
	LockRecipientTx(ctx context.Context, tx bun.Tx, tenantID, platform, email string) error
	// TryLockTx is LockTx without waiting: a link another transaction holds
	// answers ErrLocked at once.
	TryLockTx(ctx context.Context, tx bun.Tx, tenantID, id string) (*models.ConnectInvite, error)
	// LockTx reads the link for update. The lock is NO KEY UPDATE, so rows
	// that reference the link (its connect sessions, its events) can still be
	// written from other connections while it is held.
	LockTx(ctx context.Context, tx bun.Tx, tenantID, id string) (*models.ConnectInvite, error)
	// FindUsableTx returns the tenant's still-usable link for platform sent to
	// email other than excludeID, or sql.ErrNoRows.
	FindUsableTx(ctx context.Context, db bun.IDB, tenantID, platform, email, excludeID string, now time.Time) (*models.ConnectInvite, error)
	// RevokeTx revokes a link that isn't closed. It reports whether it did.
	RevokeTx(ctx context.Context, db bun.IDB, tenantID, id string, now time.Time) (bool, error)
	// ExtendTx moves a link's expiry to expiresAt unless the link is closed,
	// and lists it again if it was dismissed. It reports whether it did.
	ExtendTx(ctx context.Context, db bun.IDB, tenantID, id string, expiresAt time.Time) (bool, error)
	// MarkEmailedTx counts one more email of the link to its recipient and
	// returns the new count.
	MarkEmailedTx(ctx context.Context, db bun.IDB, tenantID, id string) (int, error)
	// Dismiss hides a revoked or expired link from the default list. It
	// reports whether it did.
	Dismiss(ctx context.Context, tenantID, id string, now time.Time) (bool, error)
	// MarkOpened records the first time the link's page was opened, moving a
	// pending link to opened. It reports whether this call recorded it.
	MarkOpened(ctx context.Context, tenantID, id string, now time.Time) (bool, error)
	// MarkFailed records a failed sign-in on a link that isn't closed. It
	// reports whether it did.
	MarkFailedTx(ctx context.Context, db bun.IDB, tenantID, id, code string, now time.Time) (bool, error)
	// MarkConnectedTx closes the link with the account it connected, unless
	// it already connected one. It reports whether this call closed it.
	MarkConnectedTx(ctx context.Context, db bun.IDB, tenantID, id, accountID string, display *models.ConnectInviteAccount, now time.Time) (bool, error)
	// HasFailureSince reports whether the link logged a failure with one of
	// codes at or after since.
	HasFailureSinceTx(ctx context.Context, db bun.IDB, tenantID, inviteID string, codes []string, since time.Time) (bool, error)
	// LinkAccounts records on the tenant's accounts the connect link that
	// connected each, the latest one when several did. It returns how many
	// accounts changed.
	LinkAccounts(ctx context.Context, tenantID string) (int64, error)
	// ListExpiredToNotify returns, across tenants, up to limit links that
	// expired by now without connecting or being revoked and whose creator
	// wasn't told yet.
	ListExpiredToNotify(ctx context.Context, now time.Time, limit int) ([]models.ConnectInvite, error)
	// MarkExpiredNotifiedTx records that a link's creator is told it expired,
	// if it still qualifies as of now: expired, not connected or revoked, and
	// not told yet. It reports whether this call recorded it.
	MarkExpiredNotifiedTx(ctx context.Context, db bun.IDB, id string, now time.Time) (bool, error)
	// HasBounceTx reports whether the link logged a bounce of its send-th
	// email.
	HasBounceTx(ctx context.Context, db bun.IDB, inviteID string, send int) (bool, error)
	// SetEmailBouncedTx records that the link's latest email bounced.
	SetEmailBouncedTx(ctx context.Context, db bun.IDB, tenantID, id string, now time.Time) error
	// ClaimNoticeTx clears an event's pending notice, so whoever tells the
	// creator does it once. It reports whether this call claimed it; a
	// concurrent claim waits for this one's transaction and then finds
	// nothing to claim.
	ClaimNoticeTx(ctx context.Context, db bun.IDB, eventID string) (bool, error)
	// ListPendingNotices returns, across tenants, up to limit events whose
	// creator still has to be told, oldest first.
	ListPendingNotices(ctx context.Context, limit int) ([]models.ConnectInviteEvent, error)
	// LatestEvent returns the link's newest event of one of types, or
	// sql.ErrNoRows.
	LatestEvent(ctx context.Context, tenantID, inviteID string, types []string) (*models.ConnectInviteEvent, error)
	// ListByIDs returns the tenant's links with the given ids; unknown ids are
	// skipped.
	ListByIDs(ctx context.Context, tenantID string, ids []string) ([]models.ConnectInvite, error)
	// AddEventTx appends an entry to a link's timeline.
	AddEventTx(ctx context.Context, db bun.IDB, ev *models.ConnectInviteEvent) error
	// ListEvents returns a link's timeline, oldest first.
	ListEvents(ctx context.Context, tenantID, inviteID string) ([]models.ConnectInviteEvent, error)
}

type connectInviteRepository struct {
	db *bun.DB
}

func NewConnectInviteRepository(db *bun.DB) ConnectInviteRepository {
	return &connectInviteRepository{db: db}
}

// notClosed keeps a write to links that can still change.
func notClosed(q *bun.UpdateQuery) *bun.UpdateQuery {
	return q.Where("status NOT IN (?)", bun.List([]string{models.ConnectInviteConnected, models.ConnectInviteRevoked}))
}

func (r *connectInviteRepository) CreateTx(ctx context.Context, db bun.IDB, inv *models.ConnectInvite) error {
	_, err := db.NewInsert().Model(inv).Exec(ctx)
	return err
}

func (r *connectInviteRepository) GetByHash(ctx context.Context, hash string) (*models.ConnectInvite, error) {
	inv := new(models.ConnectInvite)
	if err := r.db.NewSelect().Model(inv).Where("ci.token_hash = ?", hash).Scan(ctx); err != nil {
		return nil, err
	}
	return inv, nil
}

func (r *connectInviteRepository) Get(ctx context.Context, tenantID, id string) (*models.ConnectInvite, error) {
	inv := new(models.ConnectInvite)
	if err := r.db.NewSelect().Model(inv).
		Where("ci.id = ?", id).
		Where("ci.tenant_id = ?", tenantID).
		Scan(ctx); err != nil {
		return nil, err
	}
	return inv, nil
}

func (r *connectInviteRepository) List(ctx context.Context, tenantID string, all bool, now time.Time) ([]models.ConnectInvite, error) {
	var out []models.ConnectInvite
	q := r.db.NewSelect().Model(&out).
		Where("ci.tenant_id = ?", tenantID).
		OrderExpr("ci.created_at DESC, ci.id DESC")
	if !all {
		cutoff := now.Add(-connectInviteClosedAfter)
		q = q.Where("ci.dismissed_at IS NULL").
			// A closed link stays listed for 30 days after it closed: from when
			// it connected, was revoked, or expired.
			Where("NOT (CASE ci.status"+
				" WHEN 'connected' THEN coalesce(ci.used_at, ci.updated_at) < ?"+
				" WHEN 'revoked' THEN coalesce(ci.revoked_at, ci.updated_at) < ?"+
				" ELSE ci.expires_at < ? END)", cutoff, cutoff, cutoff)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *connectInviteRepository) LockRecipientTx(ctx context.Context, tx bun.Tx, tenantID, platform, email string) error {
	_, err := tx.NewRaw("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
		"connect_invite:"+tenantID+":"+platform+":"+email).Exec(ctx)
	return err
}

func (r *connectInviteRepository) LockTx(ctx context.Context, tx bun.Tx, tenantID, id string) (*models.ConnectInvite, error) {
	inv := new(models.ConnectInvite)
	if err := tx.NewSelect().Model(inv).
		Where("ci.id = ?", id).
		Where("ci.tenant_id = ?", tenantID).
		For("NO KEY UPDATE").
		Scan(ctx); err != nil {
		return nil, err
	}
	return inv, nil
}

// ErrLocked means another transaction holds the row.
var ErrLocked = errors.New("row locked")

func (r *connectInviteRepository) TryLockTx(ctx context.Context, tx bun.Tx, tenantID, id string) (*models.ConnectInvite, error) {
	inv := new(models.ConnectInvite)
	err := tx.NewSelect().Model(inv).
		Where("ci.id = ?", id).
		Where("ci.tenant_id = ?", tenantID).
		For("NO KEY UPDATE NOWAIT").
		Scan(ctx)
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, err
	}
	return inv, nil
}

func (r *connectInviteRepository) FindUsableTx(ctx context.Context, db bun.IDB, tenantID, platform, email, excludeID string, now time.Time) (*models.ConnectInvite, error) {
	inv := new(models.ConnectInvite)
	if err := db.NewSelect().Model(inv).
		Where("ci.tenant_id = ?", tenantID).
		Where("ci.id <> ?", excludeID).
		Where("ci.platform = ?", platform).
		Where("ci.recipient_email = ?", email).
		Where("ci.status NOT IN (?)", bun.List([]string{models.ConnectInviteConnected, models.ConnectInviteRevoked})).
		Where("ci.expires_at > ?", now).
		OrderExpr("ci.created_at DESC").
		Limit(1).
		Scan(ctx); err != nil {
		return nil, err
	}
	return inv, nil
}

func (r *connectInviteRepository) RevokeTx(ctx context.Context, db bun.IDB, tenantID, id string, now time.Time) (bool, error) {
	res, err := notClosed(db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("status = ?", models.ConnectInviteRevoked).
		Set("revoked_at = ?", now).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID)).
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) ExtendTx(ctx context.Context, db bun.IDB, tenantID, id string, expiresAt time.Time) (bool, error) {
	res, err := notClosed(db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("expires_at = ?", expiresAt).
		// A link extended after it ran out may expire again, and owes its
		// expiry notification again; one dismissed while expired works again,
		// so it is listed again.
		Set("expired_notified_at = NULL").
		Set("dismissed_at = NULL").
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID)).
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) MarkEmailedTx(ctx context.Context, db bun.IDB, tenantID, id string) (int, error) {
	var count int
	_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("email_sent_count = email_sent_count + 1").
		Set("email_status = ?", models.ConnectInviteEmailSent).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID).
		Returning("email_sent_count").
		Exec(ctx, &count)
	return count, err
}

func (r *connectInviteRepository) Dismiss(ctx context.Context, tenantID, id string, now time.Time) (bool, error) {
	res, err := r.db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("dismissed_at = ?", now).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID).
		Where("dismissed_at IS NULL").
		WhereGroup(" AND ", func(q *bun.UpdateQuery) *bun.UpdateQuery {
			return q.Where("status = ?", models.ConnectInviteRevoked).
				WhereOr("status <> ? AND expires_at <= ?", models.ConnectInviteConnected, now)
		}).
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) MarkOpened(ctx context.Context, tenantID, id string, now time.Time) (bool, error) {
	res, err := notClosed(r.db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("opened_at = ?", now).
		Set("status = CASE WHEN status = ? THEN ? ELSE status END", models.ConnectInvitePending, models.ConnectInviteOpened).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID).
		Where("opened_at IS NULL")).
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) MarkFailedTx(ctx context.Context, db bun.IDB, tenantID, id, code string, now time.Time) (bool, error) {
	res, err := notClosed(db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("status = ?", models.ConnectInviteFailed).
		Set("last_error_code = ?", code).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID)).
		Exec(ctx)
	return affectedOne(res, err)
}

// MarkConnectedTx closes a revoked link too: on a platform with no selection
// step the account exists upstream by the time the callback runs, so the
// link records what really happened.
func (r *connectInviteRepository) MarkConnectedTx(ctx context.Context, db bun.IDB, tenantID, id, accountID string, display *models.ConnectInviteAccount, now time.Time) (bool, error) {
	var account any
	if accountID != "" {
		account = accountID
	}
	q := db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("status = ?", models.ConnectInviteConnected).
		Set("used_at = ?", now).
		Set("social_account_id = ?", account).
		Set("last_error_code = ''").
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID).
		Where("status <> ?", models.ConnectInviteConnected)
	if display != nil {
		raw, err := json.Marshal(display)
		if err != nil {
			return false, err
		}
		q = q.Set("account_display = ?::jsonb", string(raw))
	}
	res, err := q.Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) HasFailureSinceTx(ctx context.Context, db bun.IDB, tenantID, inviteID string, codes []string, since time.Time) (bool, error) {
	return RowsExist(ctx, db.NewSelect().Model((*models.ConnectInviteEvent)(nil)).
		Where("cie.invite_id = ?", inviteID).
		Where("cie.tenant_id = ?", tenantID).
		Where("cie.type = ?", models.ConnectInviteEventFailed).
		Where("cie.code IN (?)", bun.List(codes)).
		Where("cie.created_at >= ?", since))
}

func (r *connectInviteRepository) LinkAccounts(ctx context.Context, tenantID string) (int64, error) {
	res, err := r.db.NewRaw(`
		UPDATE social_accounts AS sa
		SET connected_via_invite_id = latest.id
		FROM (
			SELECT DISTINCT ON (social_account_id) id, social_account_id
			FROM connect_invites
			WHERE tenant_id = ? AND status = ? AND social_account_id IS NOT NULL
			ORDER BY social_account_id, used_at DESC NULLS LAST
		) AS latest
		WHERE sa.id = latest.social_account_id
		  AND sa.tenant_id = ?
		  AND sa.connected_via_invite_id IS DISTINCT FROM latest.id`,
		tenantID, models.ConnectInviteConnected, tenantID).Exec(ctx)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// expiredNoticeStatuses are the statuses of a link that can expire unused.
var expiredNoticeStatuses = []string{models.ConnectInvitePending, models.ConnectInviteOpened, models.ConnectInviteFailed}

func (r *connectInviteRepository) ListExpiredToNotify(ctx context.Context, now time.Time, limit int) ([]models.ConnectInvite, error) {
	var out []models.ConnectInvite
	if err := r.db.NewSelect().Model(&out).
		Where("ci.status IN (?)", bun.List(expiredNoticeStatuses)).
		Where("ci.expires_at <= ?", now).
		Where("ci.expired_notified_at IS NULL").
		OrderExpr("ci.expires_at ASC").
		Limit(limit).
		Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

// MarkExpiredNotifiedTx rechecks what ListExpiredToNotify selected on, so a
// link extended since it was listed isn't marked.
func (r *connectInviteRepository) MarkExpiredNotifiedTx(ctx context.Context, db bun.IDB, id string, now time.Time) (bool, error) {
	res, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("expired_notified_at = ?", now).
		Where("id = ?", id).
		Where("expired_notified_at IS NULL").
		Where("status IN (?)", bun.List(expiredNoticeStatuses)).
		Where("expires_at <= ?", now).
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) HasBounceTx(ctx context.Context, db bun.IDB, inviteID string, send int) (bool, error) {
	return RowsExist(ctx, db.NewSelect().Model((*models.ConnectInviteEvent)(nil)).
		Where("cie.invite_id = ?", inviteID).
		Where("cie.type = ?", models.ConnectInviteEventEmailBounced).
		Where("(cie.data->>'send')::int = ?", send))
}

func (r *connectInviteRepository) SetEmailBouncedTx(ctx context.Context, db bun.IDB, tenantID, id string, now time.Time) error {
	_, err := db.NewUpdate().Model((*models.ConnectInvite)(nil)).
		Set("email_status = ?", models.ConnectInviteEmailBounced).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("tenant_id = ?", tenantID).
		Exec(ctx)
	return err
}

func (r *connectInviteRepository) ClaimNoticeTx(ctx context.Context, db bun.IDB, eventID string) (bool, error) {
	res, err := db.NewUpdate().Model((*models.ConnectInviteEvent)(nil)).
		Set("notice_pending = FALSE").
		Where("id = ?", eventID).
		Where("notice_pending").
		Exec(ctx)
	return affectedOne(res, err)
}

func (r *connectInviteRepository) ListPendingNotices(ctx context.Context, limit int) ([]models.ConnectInviteEvent, error) {
	var out []models.ConnectInviteEvent
	if err := r.db.NewSelect().Model(&out).
		Where("cie.notice_pending").
		OrderExpr("cie.created_at ASC, cie.id ASC").
		Limit(limit).
		Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *connectInviteRepository) LatestEvent(ctx context.Context, tenantID, inviteID string, types []string) (*models.ConnectInviteEvent, error) {
	ev := new(models.ConnectInviteEvent)
	if err := r.db.NewSelect().Model(ev).
		Where("cie.invite_id = ?", inviteID).
		Where("cie.tenant_id = ?", tenantID).
		Where("cie.type IN (?)", bun.List(types)).
		OrderExpr("cie.created_at DESC, cie.id DESC").
		Limit(1).
		Scan(ctx); err != nil {
		return nil, err
	}
	return ev, nil
}

func (r *connectInviteRepository) ListByIDs(ctx context.Context, tenantID string, ids []string) ([]models.ConnectInvite, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []models.ConnectInvite
	if err := r.db.NewSelect().Model(&out).
		Where("ci.tenant_id = ?", tenantID).
		Where("ci.id IN (?)", bun.List(ids)).
		Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *connectInviteRepository) AddEventTx(ctx context.Context, db bun.IDB, ev *models.ConnectInviteEvent) error {
	_, err := db.NewInsert().Model(ev).Exec(ctx)
	return err
}

func (r *connectInviteRepository) ListEvents(ctx context.Context, tenantID, inviteID string) ([]models.ConnectInviteEvent, error) {
	var out []models.ConnectInviteEvent
	if err := r.db.NewSelect().Model(&out).
		Where("cie.invite_id = ?", inviteID).
		Where("cie.tenant_id = ?", tenantID).
		OrderExpr("cie.created_at ASC, cie.id ASC").
		Scan(ctx); err != nil {
		return nil, err
	}
	return out, nil
}
