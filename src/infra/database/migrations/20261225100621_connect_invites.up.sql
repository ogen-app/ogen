-- Connect links: a workspace owner sends a link, and whoever owns the social
-- account connects (or reconnects) it without an Ogen login.
--
-- Only the sha256 of the token is looked up (token_hash). token_sealed is an
-- envelope-encrypted copy, so an owner can copy the link again after creating
-- it. Expired is not a status: a link that is pending, opened or failed is
-- expired once expires_at has passed. failed is not terminal; the link can be
-- tried again until it expires, connects or is revoked.
--
-- Looked up by hash before a tenant is known (the public pages), so the table
-- carries a plain tenant_id and the owner endpoints filter on it.
CREATE TABLE connect_invites (
    id                   TEXT        PRIMARY KEY,
    tenant_id            TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    platform             TEXT        NOT NULL,
    reconnect_account_id TEXT        REFERENCES social_accounts (id) ON DELETE SET NULL,
    token_hash           TEXT        NOT NULL UNIQUE,
    token_sealed         BYTEA       NOT NULL,
    recipient_name       TEXT        NOT NULL DEFAULT '',
    recipient_email      TEXT        NOT NULL DEFAULT '',
    note                 TEXT        NOT NULL DEFAULT '' CHECK (char_length(note) <= 500),
    created_by           TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    status               TEXT        NOT NULL DEFAULT 'pending'
                             CHECK (status IN ('pending', 'opened', 'connected', 'failed', 'revoked')),
    last_error_code      TEXT        NOT NULL DEFAULT '',
    expires_at           TIMESTAMPTZ NOT NULL,
    opened_at            TIMESTAMPTZ,
    used_at              TIMESTAMPTZ,
    revoked_at           TIMESTAMPTZ,
    dismissed_at         TIMESTAMPTZ,
    expired_notified_at  TIMESTAMPTZ,
    -- The account the link connected, and how it looked when it did. The
    -- account may not be mirrored into social_accounts yet, so no foreign key.
    social_account_id    TEXT,
    account_display      JSONB,
    email_sent_count     INTEGER     NOT NULL DEFAULT 0,
    email_status         TEXT        NOT NULL DEFAULT '' CHECK (email_status IN ('', 'sent', 'bounced')),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The owner's "Sent links" list, newest first.
CREATE INDEX idx_connect_invites_tenant_created ON connect_invites (tenant_id, created_at DESC);

-- What happened to a link, for its details timeline.
CREATE TABLE connect_invite_events (
    id         TEXT        PRIMARY KEY,
    invite_id  TEXT        NOT NULL REFERENCES connect_invites (id) ON DELETE CASCADE,
    tenant_id  TEXT        NOT NULL,
    type       TEXT        NOT NULL,
    code       TEXT        NOT NULL DEFAULT '',
    data       JSONB,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_connect_invite_events_invite ON connect_invite_events (invite_id, created_at);

-- A connect started from a link carries it, so the OAuth callback and the
-- picker can answer on the link's public pages.
ALTER TABLE zernio_connect_sessions
    ADD COLUMN invite_id TEXT REFERENCES connect_invites (id) ON DELETE CASCADE;

CREATE INDEX idx_zernio_connect_sessions_invite ON zernio_connect_sessions (invite_id) WHERE invite_id IS NOT NULL;

-- The link an account was connected through, when it was. The account sync
-- leaves it alone.
ALTER TABLE social_accounts
    ADD COLUMN connected_via_invite_id TEXT REFERENCES connect_invites (id) ON DELETE SET NULL;
