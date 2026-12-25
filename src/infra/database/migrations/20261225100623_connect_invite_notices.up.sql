-- An outcome of a connect link (it connected, or a sign-in failed in a way the
-- recipient can fix) that its creator still has to be told about. The outcome
-- commits with notice_pending set; telling the creator (notification and
-- email) commits with it cleared. A notice that fails is retried by the
-- connect-link sweep, and the outcome itself never depends on it.
ALTER TABLE connect_invite_events
    ADD COLUMN notice_pending BOOLEAN NOT NULL DEFAULT FALSE;

CREATE INDEX idx_connect_invite_events_notice_pending ON connect_invite_events (created_at) WHERE notice_pending;
