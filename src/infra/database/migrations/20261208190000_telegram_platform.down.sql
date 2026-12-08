DELETE FROM platforms WHERE zernio_id = 'telegram';

DROP TABLE IF EXISTS telegram_pending_chats;

ALTER TABLE posts
    DROP COLUMN IF EXISTS unpublished_at,
    DROP COLUMN IF EXISTS platform_options;

ALTER TABLE social_accounts
    DROP COLUMN IF EXISTS publish_issue_at,
    DROP COLUMN IF EXISTS publish_issue,
    DROP COLUMN IF EXISTS chat_id,
    DROP COLUMN IF EXISTS chat_type;

ALTER TABLE platforms
    DROP COLUMN IF EXISTS allowed_group_ids,
    DROP COLUMN IF EXISTS live_edit_supported,
    DROP COLUMN IF EXISTS analytics_supported,
    DROP COLUMN IF EXISTS connect_mode;
