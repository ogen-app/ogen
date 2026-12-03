-- The post type a version was saved with, for the saves that change it:
-- splitting a post into a thread, a clone's first version, a restore. Restoring
-- such a version brings the type back with the body, so undoing a split is one
-- restore. Versions saved before, and edits that keep the type, stay NULL, and
-- restoring them leaves the type as it is.
ALTER TABLE post_versions
    ADD COLUMN platform_post_type TEXT;
