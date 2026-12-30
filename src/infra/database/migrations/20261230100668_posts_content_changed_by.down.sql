CREATE OR REPLACE FUNCTION posts_touch_content_changed() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    NEW.content_changed_at := clock_timestamp();
    RETURN NEW;
END;
$$;

ALTER TABLE posts DROP COLUMN IF EXISTS content_changed_by;
