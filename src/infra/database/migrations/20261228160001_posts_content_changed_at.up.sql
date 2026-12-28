-- When a post's body last changed. An adaptation is behind its set's original
-- when the original's text moved on from the version the adaptation was made
-- from; this is when it did. Plain saves write no version, so a trigger keeps
-- it for every write path (editor autosave, assistant, restore, split, live
-- edit, undo). Title, media and schedule changes leave it alone.
ALTER TABLE posts ADD COLUMN content_changed_at TIMESTAMPTZ NOT NULL DEFAULT now();

UPDATE posts SET content_changed_at = updated_at WHERE content_changed_at IS DISTINCT FROM updated_at;

-- clock_timestamp(), not now(): a long transaction must not stamp a change
-- with its start time.
CREATE FUNCTION posts_touch_content_changed() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    NEW.content_changed_at := clock_timestamp();
    RETURN NEW;
END;
$$;

CREATE TRIGGER posts_content_changed
    BEFORE UPDATE OF content ON posts
    FOR EACH ROW
    WHEN (OLD.content IS DISTINCT FROM NEW.content)
    EXECUTE FUNCTION posts_touch_content_changed();
