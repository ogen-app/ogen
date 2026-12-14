ALTER TABLE posts
    DROP COLUMN IF EXISTS language_kept,
    DROP COLUMN IF EXISTS language;
