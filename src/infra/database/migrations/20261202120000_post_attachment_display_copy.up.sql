-- Failed attempts at an image attachment's display copy (its ≤800px copy in
-- thumbnail_s3_key). The backfill sweep gives up on an image after a few, so
-- one it can never render is not retried on every pass.
ALTER TABLE post_attachments
    ADD COLUMN IF NOT EXISTS display_copy_failures smallint NOT NULL DEFAULT 0;

-- The sweep's backlog: images with no display copy yet. Once the backfill
-- has run this holds only the small images that need none, so a pass stays
-- cheap.
CREATE INDEX IF NOT EXISTS post_attachments_display_copy_backlog_idx
    ON post_attachments (created_at)
    WHERE mime_type LIKE 'image/%' AND COALESCE(thumbnail_s3_key, '') = '';
