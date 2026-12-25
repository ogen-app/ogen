ALTER TABLE social_accounts DROP COLUMN IF EXISTS connected_via_invite_id;
DROP INDEX IF EXISTS idx_zernio_connect_sessions_invite;
ALTER TABLE zernio_connect_sessions DROP COLUMN IF EXISTS invite_id;
DROP TABLE IF EXISTS connect_invite_events;
DROP TABLE IF EXISTS connect_invites;
