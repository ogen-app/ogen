package repository

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/ogen-app/ogen/src/domain/models"
)

// PostAttachmentRepository persists image attachments bound to a Post.
type PostAttachmentRepository interface {
	ListByPostID(ctx context.Context, postID string) ([]models.PostAttachment, error)
	// ListByPostIDs returns the attachments of every post in postIDs in one
	// query, per post with the whole-post media first, then thread segments in
	// order, each by position.
	ListByPostIDs(ctx context.Context, postIDs []string) ([]models.PostAttachment, error)
	ListS3KeysByPostID(ctx context.Context, postID string) ([]string, error)
	// CoverKeysByPostIDs returns, per post, the storage key of the picture a
	// post card leads with: the first attachment (thread root first, then by
	// position) that a browser can draw — its rendered thumbnail (PDF first
	// page, video poster, an image's display copy) or, for a small drawable
	// image with no copy, the image itself. Posts with
	// no drawable attachment are absent from the map. One query for the whole
	// list, so a calendar of N posts never costs N lookups.
	CoverKeysByPostIDs(ctx context.Context, postIDs []string) (map[string]string, error)
	GetByID(ctx context.Context, id string) (*models.PostAttachment, error)
	// CreateAtNextPosition inserts att and assigns it the next free
	// position for its post in a single atomic statement, so concurrent
	// uploads to the same post never trip the (post_id, position)
	// unique constraint. att.Position is overwritten with the assigned
	// value on success.
	CreateAtNextPosition(ctx context.Context, att *models.PostAttachment) error
	// CreateFromPendingUpload is CreateAtNextPosition for a presigned upload:
	// it consumes the key's pending_uploads row in the same transaction, so
	// the attachment exists only if the sweep has not taken the object. It
	// fails with ErrPendingUploadGone when the sweep won, and with
	// ErrUploadAlreadyAttached when an earlier finalize of the key did.
	CreateFromPendingUpload(ctx context.Context, att *models.PostAttachment) error
	// Replace swaps attachment oldID for att in one transaction: att takes
	// the old row's position, segment and alt text as they are at the swap,
	// and the old row is deleted. Returns sql.ErrNoRows when oldID isn't one of
	// the post's attachments, and ErrPostSubmitted when the post was submitted
	// meanwhile.
	Replace(ctx context.Context, oldID string, att *models.PostAttachment) error
	// Patch applies every set field of p in a single UPDATE, so a PATCH request
	// either lands completely or not at all.
	Patch(ctx context.Context, id string, p AttachmentPatch) error
	// SetGeneratedAltText sets auto-generated alt text but ONLY where the user has
	// not edited it (alt_text_edited_by_user = false), and does not flip the flag.
	// The async attachment alt-text generator uses it.
	SetGeneratedAltText(ctx context.Context, id string, altText string) error
	// SetPublisherMedia records the Zernio public URL the attachment was just
	// uploaded to, and when.
	SetPublisherMedia(ctx context.Context, id, url string, uploadedAt time.Time) error
	// ReorderPositions renumbers the post's attachments to 0..n-1 to match
	// orderedIDs, in one transaction, without tripping UNIQUE(post_id, position).
	// Callers must pass every current attachment of the post exactly
	// once.
	ReorderPositions(ctx context.Context, postID string, orderedIDs []string) error
	Delete(ctx context.Context, id string) (bool, error)
	// SumSizeBytesInTenant totals size_bytes across every attachment in the ctx
	// tenant — the live usage behind the media_storage_bytes quota.
	SumSizeBytesInTenant(ctx context.Context) (int64, error)
}

// DisplayCopyRepository is what the display-copy backfill reads and writes on
// post attachments.
type DisplayCopyRepository interface {
	// ListDisplayCopyBacklog returns up to limit image attachments of active
	// tenants, oldest first, that have no display copy but need one: larger
	// than maxEdge on the long edge (or of unknown size), or of a type a
	// browser can't draw. Images that failed maxFailures times are left out.
	// Runs across tenants (a system context).
	ListDisplayCopyBacklog(ctx context.Context, maxEdge, maxFailures, limit int) ([]models.PostAttachment, error)
	// SetDisplayCopy records key as the attachment's display copy, but only
	// while it has none; it reports whether it did.
	SetDisplayCopy(ctx context.Context, id, key string) (bool, error)
	// RecordDisplayCopyFailure counts a failed attempt at the attachment's
	// display copy.
	RecordDisplayCopyFailure(ctx context.Context, id string) error
}

// AttachmentPatch is a partial update of a post attachment. Nil fields are left
// untouched. A user-supplied AltText also marks the text as user-edited, so
// async auto-generation never overwrites it. SetSegmentIndex distinguishes
// "leave as-is" from an explicit nil SegmentIndex, which detaches the
// attachment from any thread segment.
type AttachmentPatch struct {
	Position        *int
	AltText         *string
	SetSegmentIndex bool
	SegmentIndex    *int
}

func (p AttachmentPatch) empty() bool {
	return p.Position == nil && p.AltText == nil && !p.SetSegmentIndex
}

type postAttachmentRepository struct {
	db *bun.DB
}

func NewPostAttachmentRepository(db *bun.DB) PostAttachmentRepository {
	return &postAttachmentRepository{db: db}
}

func NewDisplayCopyRepository(db *bun.DB) DisplayCopyRepository {
	return &postAttachmentRepository{db: db}
}

func (r *postAttachmentRepository) ListByPostID(ctx context.Context, postID string) ([]models.PostAttachment, error) {
	var atts []models.PostAttachment
	err := r.db.NewSelect().
		Model(&atts).
		Where("pa.post_id = ?", postID).
		OrderExpr("position ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return atts, nil
}

func (r *postAttachmentRepository) ListByPostIDs(ctx context.Context, postIDs []string) ([]models.PostAttachment, error) {
	if len(postIDs) == 0 {
		return nil, nil
	}
	var atts []models.PostAttachment
	err := r.db.NewSelect().
		Model(&atts).
		Where("pa.post_id IN (?)", bun.List(postIDs)).
		OrderExpr("pa.post_id, pa.segment_index ASC NULLS FIRST, pa.position ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return atts, nil
}

func (r *postAttachmentRepository) SumSizeBytesInTenant(ctx context.Context) (int64, error) {
	var total int64
	err := r.db.NewSelect().
		Model((*models.PostAttachment)(nil)).
		ColumnExpr("COALESCE(SUM(pa.size_bytes), 0)").
		Scan(ctx, &total)
	return total, err
}

func (r *postAttachmentRepository) GetByID(ctx context.Context, id string) (*models.PostAttachment, error) {
	att := new(models.PostAttachment)
	err := r.db.NewSelect().Model(att).Where("pa.id = ?", id).Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, err
	}
	return att, nil
}

// coverImageMimes are the attachment image types a browser draws directly —
// the publishable set (platforms.AttachmentKind), so no HEIC/TIFF original is
// ever offered as a cover.
var coverImageMimes = []string{"image/jpeg", "image/png", "image/webp", "image/gif"}

func (r *postAttachmentRepository) CoverKeysByPostIDs(ctx context.Context, postIDs []string) (map[string]string, error) {
	if len(postIDs) == 0 {
		return map[string]string{}, nil
	}
	var rows []struct {
		PostID string `bun:"post_id"`
		Key    string `bun:"cover_key"`
	}
	err := r.db.NewSelect().
		Model((*models.PostAttachment)(nil)).
		DistinctOn("pa.post_id").
		Column("pa.post_id").
		ColumnExpr("COALESCE(NULLIF(pa.thumbnail_s3_key, ''), pa.s3_key) AS cover_key").
		Where("pa.post_id IN (?)", bun.List(postIDs)).
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("COALESCE(pa.thumbnail_s3_key, '') <> ''").
				WhereOr("pa.mime_type IN (?)", bun.List(coverImageMimes))
		}).
		OrderExpr("pa.post_id, pa.segment_index ASC NULLS FIRST, pa.position ASC").
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]string, len(rows))
	for _, row := range rows {
		keys[row.PostID] = row.Key
	}
	return keys, nil
}

func (r *postAttachmentRepository) ListDisplayCopyBacklog(ctx context.Context, maxEdge, maxFailures, limit int) ([]models.PostAttachment, error) {
	var atts []models.PostAttachment
	err := r.db.NewSelect().
		Model(&atts).
		Where("pa.mime_type LIKE 'image/%'").
		Where("COALESCE(pa.thumbnail_s3_key, '') = ''").
		Where("pa.display_copy_failures < ?", maxFailures).
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.Where("GREATEST(pa.width, pa.height) > ?", maxEdge).
				WhereOr("pa.width = 0 OR pa.height = 0").
				WhereOr("pa.mime_type NOT IN (?)", bun.List(coverImageMimes))
		}).
		Where("EXISTS (SELECT 1 FROM tenants t WHERE t.id = pa.tenant_id AND t.status = ?)", models.TenantStatusActive).
		OrderExpr("pa.created_at ASC").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return atts, nil
}

func (r *postAttachmentRepository) SetDisplayCopy(ctx context.Context, id, key string) (bool, error) {
	res, err := r.db.NewUpdate().
		Model((*models.PostAttachment)(nil)).
		Set("thumbnail_s3_key = ?", key).
		Where("id = ?", id).
		Where("COALESCE(thumbnail_s3_key, '') = ''").
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (r *postAttachmentRepository) RecordDisplayCopyFailure(ctx context.Context, id string) error {
	_, err := r.db.NewUpdate().
		Model((*models.PostAttachment)(nil)).
		Set("display_copy_failures = display_copy_failures + 1").
		Where("id = ?", id).
		Exec(ctx)
	return err
}

func (r *postAttachmentRepository) ListS3KeysByPostID(ctx context.Context, postID string) ([]string, error) {
	// Returns both the primary blob key and any non-empty thumbnail key
	// so the cascade-delete hook clears every object owned by
	// the post in one pass.
	var rows []struct {
		S3Key          string `bun:"s3_key"`
		ThumbnailS3Key string `bun:"thumbnail_s3_key"`
	}
	err := r.db.NewSelect().
		Model((*models.PostAttachment)(nil)).
		Column("s3_key", "thumbnail_s3_key").
		Where("post_id = ?", postID).
		Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(rows)*2)
	for _, row := range rows {
		if row.S3Key != "" {
			keys = append(keys, row.S3Key)
		}
		if row.ThumbnailS3Key != "" {
			keys = append(keys, row.ThumbnailS3Key)
		}
	}
	return keys, nil
}

func (r *postAttachmentRepository) CreateAtNextPosition(ctx context.Context, att *models.PostAttachment) error {
	return r.create(ctx, att, false)
}

func (r *postAttachmentRepository) CreateFromPendingUpload(ctx context.Context, att *models.PostAttachment) error {
	return r.create(ctx, att, true)
}

// create inserts att at the next position, first consuming its pending upload
// row when fromPending is set.
func (r *postAttachmentRepository) create(ctx context.Context, att *models.PostAttachment, fromPending bool) error {
	// This INSERT is raw SQL, so the TenantScoped hooks don't fire — stamp and
	// scope tenant_id by hand.
	tid, err := writeTenantID(ctx, att.TenantID)
	if err != nil {
		return err
	}
	att.TenantID = tid

	var thumb any
	if att.ThumbnailS3Key != "" {
		thumb = att.ThumbnailS3Key
	}
	// Lock the parent post row (within the tenant) for the duration of the
	// insert so two concurrent uploads to the same post serialise — otherwise
	// both could read the same MAX(position) and collide on the (post_id,
	// position) unique constraint. Postgres runs writers concurrently (SQLite
	// did not), so the serialisation must be explicit.
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Scan (not Exec) so a zero-row lock is detected: no parent post in this
		// tenant (deleted mid-upload, or a cross-tenant id) fails closed with
		// sql.ErrNoRows instead of inserting an orphaned/cross-tenant attachment.
		var locked int
		if err := tx.NewRaw(`SELECT 1 FROM posts WHERE id = ? AND tenant_id = ? FOR UPDATE`, att.PostID, tid).Scan(ctx, &locked); err != nil {
			return err
		}
		if fromPending {
			if err := consumePendingUpload(ctx, tx, att.S3Key, tid); err != nil {
				return err
			}
		}
		// segment_index is NULL for non-thread attachments; a nil
		// *int binds as NULL, a non-nil pointer as the 0-based segment.
		const q = `INSERT INTO post_attachments
			(id, post_id, tenant_id, position, segment_index, alt_text, alt_text_edited_by_user,
			 mime_type, size_bytes, width, height, is_animated, page_count, duration_ms, codec,
			 checksum_sha256, s3_key, thumbnail_s3_key, created_by)
			VALUES (?, ?, ?, COALESCE((SELECT MAX(position)+1 FROM post_attachments WHERE post_id=? AND tenant_id=?), 0),
			        ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			RETURNING position`
		return tx.NewRaw(q,
			att.ID, att.PostID, tid, att.PostID, tid,
			att.SegmentIndex, att.AltText, att.AltTextEditedByUser,
			att.MimeType, att.SizeBytes, att.Width, att.Height, att.IsAnimated, att.PageCount, att.DurationMs, att.Codec,
			att.ChecksumSHA256, att.S3Key, thumb, att.CreatedBy,
		).Scan(ctx, &att.Position)
	})
}

// ErrPostSubmitted: the post went out (or is queued to) while the change was
// being prepared, so its attachments are frozen.
var ErrPostSubmitted = errors.New("repository: post was submitted")

func (r *postAttachmentRepository) Replace(ctx context.Context, oldID string, att *models.PostAttachment) error {
	tid, err := writeTenantID(ctx, att.TenantID)
	if err != nil {
		return err
	}
	att.TenantID = tid
	var thumb any
	if att.ThumbnailS3Key != "" {
		thumb = att.ThumbnailS3Key
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var status models.PostStatus
		if err := tx.NewRaw(`SELECT status FROM posts WHERE id = ? AND tenant_id = ? FOR UPDATE`, att.PostID, tid).Scan(ctx, &status); err != nil {
			return err
		}
		if status.IsSubmitted() {
			return ErrPostSubmitted
		}
		var old struct {
			Position            int    `bun:"position"`
			SegmentIndex        *int   `bun:"segment_index"`
			AltText             string `bun:"alt_text"`
			AltTextEditedByUser bool   `bun:"alt_text_edited_by_user"`
		}
		if err := tx.NewRaw(`DELETE FROM post_attachments WHERE id = ? AND post_id = ? AND tenant_id = ?
			RETURNING position, segment_index, alt_text, alt_text_edited_by_user`,
			oldID, att.PostID, tid).Scan(ctx, &old); err != nil {
			return err
		}
		att.Position, att.SegmentIndex = old.Position, old.SegmentIndex
		att.AltText, att.AltTextEditedByUser = old.AltText, old.AltTextEditedByUser
		const q = `INSERT INTO post_attachments
			(id, post_id, tenant_id, position, segment_index, alt_text, alt_text_edited_by_user,
			 mime_type, size_bytes, width, height, is_animated, page_count, duration_ms, codec,
			 checksum_sha256, s3_key, thumbnail_s3_key, created_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
		_, err := tx.NewRaw(q,
			att.ID, att.PostID, tid, att.Position, att.SegmentIndex, att.AltText, att.AltTextEditedByUser,
			att.MimeType, att.SizeBytes, att.Width, att.Height, att.IsAnimated, att.PageCount, att.DurationMs, att.Codec,
			att.ChecksumSHA256, att.S3Key, thumb, att.CreatedBy,
		).Exec(ctx)
		return err
	})
}

func (r *postAttachmentRepository) Patch(ctx context.Context, id string, p AttachmentPatch) error {
	if p.empty() {
		return nil
	}
	q := r.db.NewUpdate().Model((*models.PostAttachment)(nil)).Where("id = ?", id)
	if p.Position != nil {
		q = q.Set("position = ?", *p.Position)
	}
	if p.AltText != nil {
		q = q.Set("alt_text = ?", *p.AltText).Set("alt_text_edited_by_user = true")
	}
	if p.SetSegmentIndex {
		q = q.Set("segment_index = ?", p.SegmentIndex)
	}
	_, err := q.Exec(ctx)
	return err
}

func (r *postAttachmentRepository) SetGeneratedAltText(ctx context.Context, id string, altText string) error {
	_, err := r.db.NewUpdate().
		Model((*models.PostAttachment)(nil)).
		Set("alt_text = ?", altText).
		Where("id = ?", id).
		Where("alt_text_edited_by_user = false").
		Exec(ctx)
	return err
}

func (r *postAttachmentRepository) SetPublisherMedia(ctx context.Context, id, url string, uploadedAt time.Time) error {
	_, err := r.db.NewUpdate().
		Model((*models.PostAttachment)(nil)).
		Set("publisher_media_url = ?", url).
		Set("publisher_media_uploaded_at = ?", uploadedAt).
		Where("id = ?", id).
		Exec(ctx)
	return err
}

func (r *postAttachmentRepository) ReorderPositions(ctx context.Context, postID string, orderedIDs []string) error {
	// Model queries below fire the TenantScoped hooks, so every statement is
	// auto-scoped to the caller's tenant (this runs in the request context).
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Shift every attachment of the post into a disjoint high range first.
		// UNIQUE(post_id, position) is checked per row, so renumbering to 0..n-1
		// directly would transiently collide with a sibling that still holds a
		// target position. Choosing offset = maxPos+1 keeps the shifted range
		// (> maxPos) disjoint from the target range (0..n-1), so the shift and
		// the renumber are both collision-free row by row.
		var maxPos int
		if err := tx.NewSelect().
			Model((*models.PostAttachment)(nil)).
			ColumnExpr("COALESCE(MAX(position), -1)").
			Where("post_id = ?", postID).
			Scan(ctx, &maxPos); err != nil {
			return err
		}
		if _, err := tx.NewUpdate().
			Model((*models.PostAttachment)(nil)).
			Set("position = position + ?", maxPos+1).
			Where("post_id = ?", postID).
			Exec(ctx); err != nil {
			return err
		}
		// One statement renumbers every listed attachment to its index in
		// orderedIDs.
		_, err := tx.NewUpdate().
			Model((*models.PostAttachment)(nil)).
			Set("position = array_position(?::text[], id) - 1", pgdialect.Array(orderedIDs)).
			Where("post_id = ?", postID).
			Where("id = ANY(?)", pgdialect.Array(orderedIDs)).
			Exec(ctx)
		return err
	})
}

func (r *postAttachmentRepository) Delete(ctx context.Context, id string) (bool, error) {
	res, err := r.db.NewDelete().
		Model((*models.PostAttachment)(nil)).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}
