-- A social account's picture is a platform CDN link (Zernio's profilePicture,
-- kept in avatar_url) that expires, and Zernio keeps sending the link it got
-- at connect. So the API serves a small copy in our storage instead:
-- avatar_key is the copy, avatar_key_source the link it was made from, and
-- avatar_copy_failures the failed attempts at the current link (reset when
-- the link changes).
ALTER TABLE social_accounts
    ADD COLUMN IF NOT EXISTS avatar_key TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS avatar_key_source TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS avatar_copy_failures SMALLINT NOT NULL DEFAULT 0;

-- The accounts whose current link has no copy yet.
CREATE INDEX IF NOT EXISTS social_accounts_avatar_copy_backlog_idx
    ON social_accounts (tenant_id)
    WHERE deleted_at IS NULL AND avatar_url <> '' AND avatar_url <> avatar_key_source;
