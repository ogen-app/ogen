-- Pinterest boards of each connected account, refreshed from Zernio when
-- stale. is_default and last_used_at are Ogen's own: Zernio can set an
-- account's default board but never reports which one it is. No FK to
-- social_accounts: the default board is recorded right after the connect
-- step, before the account sync has mirrored the account.
CREATE TABLE IF NOT EXISTS social_account_boards (
    tenant_id         TEXT        NOT NULL,
    social_account_id TEXT        NOT NULL,
    board_id          TEXT        NOT NULL,
    name              TEXT        NOT NULL,
    description       TEXT        NOT NULL DEFAULT '',
    privacy           TEXT        NOT NULL DEFAULT '',
    url               TEXT        NOT NULL DEFAULT '',
    is_default        BOOLEAN     NOT NULL DEFAULT false,
    last_used_at      TIMESTAMPTZ,
    refreshed_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (social_account_id, board_id)
);

CREATE INDEX IF NOT EXISTS social_account_boards_tenant_idx
    ON social_account_boards (tenant_id, social_account_id);

-- One default board per account.
CREATE UNIQUE INDEX IF NOT EXISTS social_account_boards_default_idx
    ON social_account_boards (social_account_id)
    WHERE is_default;

-- An account's own options (e.g. tag_links for destination-link UTM tags).
ALTER TABLE social_accounts
    ADD COLUMN IF NOT EXISTS settings JSONB NOT NULL DEFAULT '{}'::jsonb;
