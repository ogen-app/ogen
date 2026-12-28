DROP TRIGGER IF EXISTS posts_content_changed ON posts;
DROP FUNCTION IF EXISTS posts_touch_content_changed();
ALTER TABLE posts DROP COLUMN IF EXISTS content_changed_at;
