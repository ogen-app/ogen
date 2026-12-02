DROP INDEX IF EXISTS post_attachments_display_copy_backlog_idx;

ALTER TABLE post_attachments
    DROP COLUMN IF EXISTS display_copy_failures;
