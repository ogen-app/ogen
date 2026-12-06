DROP INDEX IF EXISTS social_accounts_avatar_copy_backlog_idx;

ALTER TABLE social_accounts
    DROP COLUMN IF EXISTS avatar_copy_failures,
    DROP COLUMN IF EXISTS avatar_key_source,
    DROP COLUMN IF EXISTS avatar_key;
