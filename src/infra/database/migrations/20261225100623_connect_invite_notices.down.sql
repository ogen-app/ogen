DROP INDEX IF EXISTS idx_connect_invite_events_notice_pending;
ALTER TABLE connect_invite_events DROP COLUMN IF EXISTS notice_pending;
