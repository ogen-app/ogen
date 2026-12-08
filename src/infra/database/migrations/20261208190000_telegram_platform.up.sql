-- Telegram channels and groups.
--
-- Platforms gain three capability columns and a tenant-group audience:
--   connect_mode          'oauth' (Zernio sign-in redirect) or 'telegram_bot'
--                         (Zernio's bot made an admin of a chat).
--   analytics_supported   false = never ask Zernio for stats (Telegram has none).
--   live_edit_supported   true = a published post's text can be edited.
--   allowed_group_ids     tenant group ids that may use an enabled platform;
--                         [] = every workspace.
ALTER TABLE platforms
    ADD COLUMN connect_mode        TEXT    NOT NULL DEFAULT 'oauth',
    ADD COLUMN analytics_supported BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN live_edit_supported BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN allowed_group_ids   JSONB   NOT NULL DEFAULT '[]';

-- A connected Telegram chat: its type and id from Zernio's connect answer, and
-- the reason publishing to it stopped working (the bot lost its admin rights).
-- publish_issue is set by a failed publish and cleared by the next success or
-- a re-connect; the health sweep never touches it.
ALTER TABLE social_accounts
    ADD COLUMN chat_type        TEXT,
    ADD COLUMN chat_id          TEXT,
    ADD COLUMN publish_issue    TEXT,
    ADD COLUMN publish_issue_at TIMESTAMPTZ;

-- The chat a Telegram connect reported, kept until the sync worker has
-- mirrored the account: Zernio's account list doesn't carry the chat type, so
-- the worker copies it onto the account row and deletes the entry.
CREATE TABLE telegram_pending_chats (
    account_id TEXT PRIMARY KEY,
    tenant_id  TEXT NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    chat_type  TEXT NOT NULL,
    chat_id    TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_telegram_pending_chats_tenant ON telegram_pending_chats (tenant_id);

-- Per-post network options (Telegram: silent, link preview, protect content,
-- forum topic) and the time a published post was deleted from the network.
ALTER TABLE posts
    ADD COLUMN platform_options JSONB,
    ADD COLUMN unpublished_at   TIMESTAMPTZ;

-- The Telegram row, disabled. enabled is written explicitly: raw SQL is the
-- seam for disabled seeds. Limits from docs.zernio.com/platforms/telegram
-- (2026-12-08): text 4096, caption 1024, albums of 2–10 photos and videos,
-- images 10 MB, videos 50 MB, no alt text, no first comment, no threads.
INSERT INTO platforms
    (id, name, post_types, cadence, constraints, image_constraints, pdf_constraints, video_constraints, text_constraints,
     post_type_canvases, zernio_id, enabled, connect_supported, supported_post_types, sort_order,
     connect_mode, analytics_supported, live_edit_supported)
VALUES (
    'Tg8bWx2RmQ4c', 'Telegram',
    '{"text-post":"Text post","image-post":"Photo","album":"Album (2–10 photos and videos)","video":"Video"}',
    '3–7 posts per week',
    'a broadcast to subscribers who chose to follow the channel: personal, direct tone, as if writing to regulars; open with a bold lead line, then short paragraphs; use formatting (bold, italic, links, quotes) instead of hashtags; text posts up to 4096 characters, but with photos or videos the caption is capped at 1024 characters; no title, no first comment, no threads',
    '{"max_file_size_bytes":10485760,"allowed_formats":["jpeg","png","webp","gif"],"animated_gif_supported":false,"max_attachments_per_post":10,"max_alt_text_chars":0}',
    '{}',
    '{"max_file_size_bytes":52428800,"allowed_formats":["mp4","mov"],"max_duration_seconds":0,"min_duration_seconds":0,"max_width":0,"max_height":0,"allowed_aspect_ratios":[],"max_attachments_per_post":10}',
    '{"max_content_chars":4096,"per_post_type":{"image-post":1024,"album":1024,"video":1024}}',
    '{"image-post":{"width":1280,"height":1280},"album":{"width":1280,"height":1280},"video":{"width":1280,"height":720}}',
    'telegram', false, true,
    '["text-post","image-post","album","video"]', 100,
    'telegram_bot', false, true
);
