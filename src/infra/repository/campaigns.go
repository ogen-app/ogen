package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// CampaignRepository defines all persistence operations for the Campaign domain.
//
// Lifecycle (CON-156 BE 6): List and GetByID exclude soft-deleted campaigns;
// List additionally excludes archived ones (reachable via ListArchived). Delete
// soft-deletes; Archive/Unarchive toggle archived_at. All are tenant-scoped by
// the model's Before* hooks.
type CampaignRepository interface {
	List(ctx context.Context) ([]models.Campaign, error)
	ListArchived(ctx context.Context) ([]models.Campaign, error)
	// LanguagesInUse lists the distinct languages of the workspace's live
	// campaigns, the most used first; the first one is a new campaign's
	// default.
	LanguagesInUse(ctx context.Context) ([]string, error)
	Create(ctx context.Context, campaign *models.Campaign) error
	GetByID(ctx context.Context, id string) (*models.Campaign, error)
	// Update writes the whole record; excludeColumns drops the named columns
	// from the write so a PUT that omits the presence-aware content-bank fields
	// (asset_ids / use_assets) doesn't clobber a concurrent membership write.
	Update(ctx context.Context, campaign *models.Campaign, excludeColumns ...string) error
	// GetForUpdate is GetByID on a caller's transaction that also locks the
	// campaign row until the transaction ends.
	GetForUpdate(ctx context.Context, db bun.IDB, id string) (*models.Campaign, error)
	// UpdateColumns writes only the named columns (and updated_at) on db, a
	// caller's transaction or nil for none, so a narrow change never restates
	// fields another write may have changed.
	UpdateColumns(ctx context.Context, db bun.IDB, campaign *models.Campaign, columns ...string) error
	// SetDates writes the campaign's dates only while they still are oldStart
	// and oldEnd. It reports false, writing nothing, when they changed since
	// or the campaign is gone.
	SetDates(ctx context.Context, id string, oldStart, oldEnd, start, end *time.Time) (bool, error)
	Delete(ctx context.Context, id string) (bool, error)
	// DeleteTx is Delete on a caller's transaction, so the delete commits
	// together with whatever the caller unschedules alongside it.
	DeleteTx(ctx context.Context, db bun.IDB, id string) (bool, error)
	Archive(ctx context.Context, id string) (bool, error)
	Unarchive(ctx context.Context, id string) (bool, error)
	// AddAssetIDs / RemoveAssetID are the membership write path: they mutate
	// campaigns.asset_ids (and keep use_assets derived from it), in one atomic
	// UPDATE, so attaching or detaching one document never round-trips the
	// whole record and concurrent adds of different ids don't clobber each
	// other. Both return the hydrated campaign, or sql.ErrNoRows if it doesn't
	// exist (in this tenant).
	AddAssetIDs(ctx context.Context, id string, assetIDs []string) (*models.Campaign, error)
	RemoveAssetID(ctx context.Context, id, assetID string) (*models.Campaign, error)
	// SetAssetIDsIf replaces asset_ids and use_assets on db (nil uses the
	// repository's DB) only while the row still holds was and wasUse, in one
	// statement that writes no other column. Returns false when they differ
	// or the campaign is gone.
	SetAssetIDsIf(ctx context.Context, db bun.IDB, id string, was []string, wasUse bool, ids []string, use bool) (bool, error)
	// ChangeAssetIDs adds and removes assets in one transaction that holds
	// the campaign row, keeping use_assets derived from the set, and returns
	// the campaign as it was and as it is now, so a snapshot of either
	// includes no other write. It returns sql.ErrNoRows like AddAssetIDs.
	ChangeAssetIDs(ctx context.Context, id string, add, remove []string) (before, after *models.Campaign, err error)
	// CountActive counts the tenant's live campaigns — neither soft-deleted nor
	// archived (mirrors List) — the active_campaigns quota.
	CountActive(ctx context.Context) (int64, error)
	// Exists reports whether the tenant has a non-deleted campaign id, in one
	// query and without GetByID's hydration.
	Exists(ctx context.Context, id string) (bool, error)
	// CreatedBetween returns id + created_at for the tenant's non-deleted
	// campaigns created in [from, to) — a zero from means unbounded-low — newest
	// first, optionally one campaign. limit 0 = no cap. Feeds the Activity daily
	// report's "campaigns_created" bucket. Archived campaigns are
	// included (they were still created that day); soft-deleted ones drop out, so
	// a deleted campaign simply leaves future recomputations.
	CreatedBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Campaign, error)

	// CON-166 phase plan. PhasePostCounts counts a campaign's posts per phase
	// (posts with no phase are not counted). ReplacePhaseWindows swaps the stored
	// manual plan for windows atomically; DeletePhaseWindows drops it (back to
	// derived). PhaseBelongsToCampaign reports whether phaseID is a phase of the
	// campaign's current type — false for an unknown/foreign campaign too.
	PhasePostCounts(ctx context.Context, campaignID string) (map[string]int, error)
	ReplacePhaseWindows(ctx context.Context, campaignID string, windows []models.CampaignPhaseWindow) error
	// ReplacePhaseWindowsTx is ReplacePhaseWindows on a caller's transaction.
	ReplacePhaseWindowsTx(ctx context.Context, db bun.IDB, campaignID string, windows []models.CampaignPhaseWindow) error
	DeletePhaseWindows(ctx context.Context, campaignID string) error
	PhaseBelongsToCampaign(ctx context.Context, campaignID, phaseID string) (bool, error)
}

type campaignRepository struct {
	db               *bun.DB
	tagRepo          TagRepository
	platformRepo     PlatformRepository
	campaignTypeRepo CampaignTypeRepository
}

// NewCampaignRepository returns a Bun-backed CampaignRepository.
func NewCampaignRepository(
	db *bun.DB,
	tagRepo TagRepository,
	platformRepo PlatformRepository,
	campaignTypeRepo CampaignTypeRepository,
) CampaignRepository {
	return &campaignRepository{
		db:               db,
		tagRepo:          tagRepo,
		platformRepo:     platformRepo,
		campaignTypeRepo: campaignTypeRepo,
	}
}

// List returns the active set: campaigns that are neither soft-deleted nor
// archived, oldest first.
func (r *campaignRepository) List(ctx context.Context) ([]models.Campaign, error) {
	return r.listFiltered(ctx, func(q *bun.SelectQuery) *bun.SelectQuery {
		return q.Where("c.archived_at IS NULL")
	})
}

// LanguagesInUse lists the distinct languages of the workspace's live
// campaigns, the most used first and a tie going to the most recently created.
func (r *campaignRepository) LanguagesInUse(ctx context.Context) ([]string, error) {
	var rows []struct {
		Language string `bun:"language"`
	}
	err := r.db.NewSelect().
		Model((*models.Campaign)(nil)).
		Column("c.language").
		Where("c.deleted_at IS NULL").
		Where("c.archived_at IS NULL").
		Where("c.language <> ''").
		GroupExpr("c.language").
		OrderExpr("count(*) DESC, max(c.created_at) DESC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row.Language
	}
	return out, nil
}

func (r *campaignRepository) CreatedBetween(ctx context.Context, from, to time.Time, campaignID string, limit int) ([]models.Campaign, error) {
	var cs []models.Campaign
	q := r.db.NewSelect().Model(&cs).
		Column("id", "created_at").
		Where("c.deleted_at IS NULL").
		Where("c.created_at < ?", to)
	if !from.IsZero() {
		q = q.Where("c.created_at >= ?", from)
	}
	if campaignID != "" {
		q = q.Where("c.id = ?", campaignID)
	}
	q = q.OrderExpr("c.created_at DESC")
	if limit > 0 {
		q = q.Limit(limit)
	}
	if err := q.Scan(ctx); err != nil {
		return nil, err
	}
	return cs, nil
}

func (r *campaignRepository) CountActive(ctx context.Context) (int64, error) {
	n, err := CountRows(ctx, r.db.NewSelect().Model((*models.Campaign)(nil)).
		Where("c.deleted_at IS NULL").
		Where("c.archived_at IS NULL"))
	return int64(n), err
}

// ListArchived returns archived (but not soft-deleted) campaigns, oldest first.
func (r *campaignRepository) ListArchived(ctx context.Context) ([]models.Campaign, error) {
	return r.listFiltered(ctx, func(q *bun.SelectQuery) *bun.SelectQuery {
		return q.Where("c.archived_at IS NOT NULL")
	})
}

// listFiltered runs the shared list query + hydration, always excluding
// soft-deleted rows and applying the caller's archived-state predicate. The
// result is never nil: bun leaves a nil slice nil when no row matches, and a
// workspace with no campaigns must read as `[]` on the wire, not `null`
// (CON-521).
func (r *campaignRepository) listFiltered(ctx context.Context, extra func(*bun.SelectQuery) *bun.SelectQuery) ([]models.Campaign, error) {
	campaigns := []models.Campaign{}
	q := extra(r.db.NewSelect().Model(&campaigns).Where("c.deleted_at IS NULL"))
	if err := q.OrderExpr("created_at ASC").Scan(ctx); err != nil {
		return nil, err
	}
	if err := hydrateCampaigns(ctx, r.db, campaigns); err != nil {
		return nil, err
	}
	return campaigns, nil
}

func (r *campaignRepository) Create(ctx context.Context, campaign *models.Campaign) error {
	_, err := r.db.NewInsert().Model(campaign).Exec(ctx)
	return err
}

// GetByID returns a single campaign by id. Soft-deleted campaigns are treated
// as gone (sql.ErrNoRows); archived campaigns are still returned so they can be
// viewed and unarchived.
func (r *campaignRepository) Exists(ctx context.Context, id string) (bool, error) {
	return RowsExist(ctx, r.db.NewSelect().Model((*models.Campaign)(nil)).
		Where("c.id = ?", id).
		Where("c.deleted_at IS NULL"))
}

func (r *campaignRepository) GetByID(ctx context.Context, id string) (*models.Campaign, error) {
	return r.get(ctx, r.db, id, false)
}

// GetForUpdate is GetByID on db, a caller's transaction, holding the
// campaign row's lock until it ends: a compare-then-write on the result can't
// be interleaved with another write to the row.
func (r *campaignRepository) GetForUpdate(ctx context.Context, db bun.IDB, id string) (*models.Campaign, error) {
	return r.get(ctx, db, id, true)
}

func (r *campaignRepository) get(ctx context.Context, db bun.IDB, id string, lock bool) (*models.Campaign, error) {
	campaign := new(models.Campaign)
	q := db.NewSelect().Model(campaign).Where("c.id = ?", id).Where("c.deleted_at IS NULL")
	if lock {
		q = q.For("UPDATE OF c")
	}
	err := q.Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	campaigns := []models.Campaign{*campaign}
	if err := hydrateCampaigns(ctx, db, campaigns); err != nil {
		return nil, err
	}
	if err := r.hydratePhaseWindows(ctx, db, &campaigns[0]); err != nil {
		return nil, err
	}
	return &campaigns[0], nil
}

// Update writes the whole campaign record. excludeColumns drops the named
// columns from the UPDATE: the CON-233 content-bank fields (asset_ids /
// use_assets) have their own atomic membership write path, so a whole-record
// PUT that omits them must leave the stored value untouched at the DB — not
// merely restate the hydrated (pre-read) value, which would clobber a
// concurrent AddAssetIDs/RemoveAssetID that landed after the caller's GetByID.
func (r *campaignRepository) Update(ctx context.Context, campaign *models.Campaign, excludeColumns ...string) error {
	q := r.db.NewUpdate().Model(campaign).WherePK()
	if len(excludeColumns) > 0 {
		q = q.ExcludeColumn(excludeColumns...)
	}
	_, err := q.Exec(ctx)
	return err
}

// UpdateColumns writes only the named columns of campaign, and updated_at,
// on db (nil uses the repository's DB).
func (r *campaignRepository) UpdateColumns(ctx context.Context, db bun.IDB, campaign *models.Campaign, columns ...string) error {
	if db == nil {
		db = r.db
	}
	campaign.UpdatedAt = time.Now().UTC()
	_, err := db.NewUpdate().Model(campaign).Column(columns...).Column("updated_at").WherePK().Exec(ctx)
	return err
}

// AddAssetIDs unions assetIDs into campaigns.asset_ids atomically.
// An empty input is a no-op read: it still validates existence and returns the
// current campaign, so the caller gets a 404 for a missing id without a
// pointless write. The TenantScoped hook scopes the UPDATE to the caller's
// tenant, so a foreign or unknown id matches zero rows and surfaces as
// sql.ErrNoRows.
func (r *campaignRepository) AddAssetIDs(ctx context.Context, id string, assetIDs []string) (*models.Campaign, error) {
	if len(assetIDs) == 0 {
		return r.GetByID(ctx, id)
	}
	payload, err := json.Marshal(assetIDs)
	if err != nil {
		return nil, err
	}
	res, err := r.db.NewUpdate().
		Model((*models.Campaign)(nil)).
		Set(jsonbIDUnionSet("asset_ids"), string(payload)).
		// Keep use_assets in lockstep with the set. The content-bank set
		// is the FE's only source of truth for this flag since CON-210 retired the
		// three-mode picker, and resolveAssets returns early when use_assets is
		// false — so without this a first attach to a brief-only campaign is
		// silently ignored by generation. A union with non-empty input is always
		// non-empty (empty input is handled by the no-op read above), so attaching
		// always turns generation on.
		Set("use_assets = ?", true).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, sql.ErrNoRows
	}
	return r.GetByID(ctx, id)
}

// RemoveAssetID drops assetID from campaigns.asset_ids atomically.
// Removal is idempotent — an absent id still matches the row (so it is not a
// 404) and leaves the set unchanged. use_assets is re-derived from the set (see
// AddAssetIDs), so detaching the last source turns generation off rather than
// leaving use_assets=true over an empty list — which collectReadyCandidateIDs
// would read as "every asset in the workspace".
func (r *campaignRepository) RemoveAssetID(ctx context.Context, id, assetID string) (*models.Campaign, error) {
	res, err := r.db.NewUpdate().
		Model((*models.Campaign)(nil)).
		Set(jsonbIDRemoveSet("asset_ids"), assetID).
		// Every SET reads the pre-update row, so `asset_ids - ?` here is exactly the
		// value being stored by the Set above: use_assets tracks the post-removal
		// length, never the stale pre-removal one.
		Set("use_assets = (jsonb_array_length(asset_ids - ?) > 0)", assetID).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, sql.ErrNoRows
	}
	return r.GetByID(ctx, id)
}

// SetAssetIDsIf is a compare-and-set of the campaign's membership. The stored
// list is compared in order, as it was read; a JSON null reads as empty.
func (r *campaignRepository) SetAssetIDsIf(ctx context.Context, db bun.IDB, id string, was []string, wasUse bool, ids []string, use bool) (bool, error) {
	if db == nil {
		db = r.db
	}
	if was == nil {
		was = []string{}
	}
	if ids == nil {
		ids = []string{}
	}
	wasJSON, err := json.Marshal(was)
	if err != nil {
		return false, err
	}
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return false, err
	}
	res, err := db.NewUpdate().
		Model((*models.Campaign)(nil)).
		Set("asset_ids = ?::jsonb", string(idsJSON)).
		Set("use_assets = ?", use).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Where("deleted_at IS NULL").
		Where("COALESCE(NULLIF(asset_ids, 'null'::jsonb), '[]'::jsonb) = ?::jsonb", string(wasJSON)).
		Where("use_assets = ?", wasUse).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ChangeAssetIDs locks the campaign, applies add and remove to its asset
// set, and writes the set and use_assets on the same transaction.
func (r *campaignRepository) ChangeAssetIDs(ctx context.Context, id string, add, remove []string) (before, after *models.Campaign, err error) {
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		c, err := r.get(ctx, tx, id, true)
		if err != nil {
			return err
		}
		was := *c
		was.AssetIDs = slices.Clone(c.AssetIDs)
		ids := slices.DeleteFunc(append(models.StringSlice{}, c.AssetIDs...), func(a string) bool { return slices.Contains(remove, a) })
		for _, a := range add {
			if !slices.Contains(ids, a) {
				ids = append(ids, a)
			}
		}
		c.AssetIDs, c.UseAssets = ids, len(ids) > 0
		if err := r.UpdateColumns(ctx, tx, c, "asset_ids", "use_assets"); err != nil {
			return err
		}
		before, after = &was, c
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return before, after, nil
}

// Delete soft-deletes a campaign by stamping deleted_at. Returns false when the
// campaign does not exist (in this tenant) or was already deleted. The row is
// retained as an operational safety net; there is no self-serve restore.
func (r *campaignRepository) Delete(ctx context.Context, id string) (bool, error) {
	var deleted bool
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		deleted, err = r.DeleteTx(ctx, tx, id)
		return err
	})
	return deleted, err
}

// DeleteTx soft-deletes the campaign and its series on db.
func (r *campaignRepository) DeleteTx(ctx context.Context, db bun.IDB, id string) (bool, error) {
	now := time.Now().UTC()
	res, err := db.NewUpdate().Model((*models.Campaign)(nil)).
		Set("deleted_at = ?", now).
		Where("id = ?", id).
		Where("deleted_at IS NULL").
		Exec(ctx)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	// The campaign's series runs go with it, and so do the series defined
	// inside it. Those are soft-deleted so posts keep their series_id.
	if _, err := db.NewDelete().Model((*models.CampaignSeriesRun)(nil)).
		Where("campaign_id = ?", id).
		Exec(ctx); err != nil {
		return false, err
	}
	_, err = db.NewUpdate().Model((*models.Series)(nil)).
		Set("deleted_at = ?", now).
		Where("campaign_id = ?", id).
		Where("deleted_at IS NULL").
		Exec(ctx)
	return err == nil, err
}

// SetDates writes the dates in one conditional UPDATE, so a change made
// since the caller read them is never overwritten.
func (r *campaignRepository) SetDates(ctx context.Context, id string, oldStart, oldEnd, start, end *time.Time) (bool, error) {
	res, err := r.db.NewUpdate().
		Model((*models.Campaign)(nil)).
		Set("start_date = ?", start).
		Set("end_date = ?", end).
		Set("updated_at = ?", time.Now().UTC()).
		Where("id = ?", id).
		Where("deleted_at IS NULL").
		Where("start_date IS NOT DISTINCT FROM ?", oldStart).
		Where("end_date IS NOT DISTINCT FROM ?", oldEnd).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Archive stamps archived_at, removing the campaign from the default active
// list. Idempotent: re-archiving an already archived campaign preserves the
// original timestamp. Returns false only when the campaign is missing or
// soft-deleted.
func (r *campaignRepository) Archive(ctx context.Context, id string) (bool, error) {
	now := time.Now().UTC()
	return r.setArchivedAt(ctx, id, &now)
}

// Unarchive clears archived_at, returning the campaign to the active list.
// Idempotent. Returns false only when the campaign is missing or soft-deleted.
func (r *campaignRepository) Unarchive(ctx context.Context, id string) (bool, error) {
	return r.setArchivedAt(ctx, id, nil)
}

// setArchivedAt sets archived_at on a live (not deleted) campaign, returning
// whether a row matched. A non-nil at archives while preserving any existing
// timestamp (re-archiving must not move it); a nil at clears the field.
func (r *campaignRepository) setArchivedAt(ctx context.Context, id string, at *time.Time) (bool, error) {
	q := r.db.NewUpdate().Model((*models.Campaign)(nil)).
		Where("id = ?", id).
		Where("deleted_at IS NULL")
	if at != nil {
		// COALESCE keeps the first archive time on a re-archive while still
		// stamping it when archived_at is currently NULL.
		q = q.Set("archived_at = COALESCE(archived_at, ?)", at)
	} else {
		q = q.Set("archived_at = NULL")
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// hydrateCampaigns fills the campaigns' tags, platforms, types and type
// lock, reading on db so a caller's transaction needs no second connection.
func hydrateCampaigns(ctx context.Context, db bun.IDB, campaigns []models.Campaign) error {
	if err := hydrateCampaignTags(ctx, db, campaigns); err != nil {
		return err
	}
	if err := hydratePlatforms(ctx, db, campaigns); err != nil {
		return err
	}
	if err := hydrateCampaignTypes(ctx, db, campaigns); err != nil {
		return err
	}
	return hydrateTypeLocked(ctx, db, campaigns)
}

func hydratePlatforms(ctx context.Context, db bun.IDB, campaigns []models.Campaign) error {
	for i := range campaigns {
		campaigns[i].Platforms = []models.Platform{}
	}
	ids := collectIDsFlat(campaigns, func(c models.Campaign) []string {
		out := make([]string, len(c.TargetPlatforms))
		for i, tp := range c.TargetPlatforms {
			out[i] = tp.ID
		}
		return out
	})
	byID, err := fetchByIDs(ctx, db, ids, func(p *models.Platform) string { return p.ID })
	if err != nil {
		return err
	}
	for i, c := range campaigns {
		for _, tp := range c.TargetPlatforms {
			if p, ok := byID[tp.ID]; ok {
				campaigns[i].Platforms = append(campaigns[i].Platforms, *p)
			}
		}
	}
	return nil
}

func hydrateCampaignTypes(ctx context.Context, db bun.IDB, campaigns []models.Campaign) error {
	ids := make([]string, 0, len(campaigns))
	for _, c := range campaigns {
		ids = append(ids, c.CampaignTypeID)
	}
	byID, err := campaignTypesByIDs(ctx, db, ids)
	if err != nil {
		return err
	}
	for i, c := range campaigns {
		if ct, ok := byID[c.CampaignTypeID]; ok {
			campaigns[i].CampaignType = ct
		}
	}
	return nil
}

func hydrateCampaignTags(ctx context.Context, db bun.IDB, campaigns []models.Campaign) error {
	for i := range campaigns {
		campaigns[i].Tags = []models.Tag{}
	}
	ids := collectIDsFlat(campaigns, func(c models.Campaign) []string { return c.TagIDs })
	byID, err := fetchByIDs(ctx, db, ids, func(t *models.Tag) string { return t.ID })
	if err != nil {
		return err
	}
	for i, c := range campaigns {
		for _, id := range c.TagIDs {
			if t, ok := byID[id]; ok {
				campaigns[i].Tags = append(campaigns[i].Tags, *t)
			}
		}
	}
	return nil
}
