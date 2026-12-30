-- Who last changed a post's body, beside when (content_changed_at), so an
-- adaptation behind its original can say whose edit it is behind. The same
-- trigger keeps both: a member's write sets updated_by in the UPDATE that
-- changes the text, and a job's write keeps the last member's, who asked for
-- it. A member who only reschedules or retitles is not the text's author. No
-- FK, as with updated_by: the reader says nobody for a member removed since.
ALTER TABLE posts ADD COLUMN content_changed_by TEXT NULL;

UPDATE posts SET content_changed_by = updated_by WHERE updated_by IS NOT NULL;

CREATE OR REPLACE FUNCTION posts_touch_content_changed() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    NEW.content_changed_at := clock_timestamp();
    NEW.content_changed_by := NEW.updated_by;
    RETURN NEW;
END;
$$;
