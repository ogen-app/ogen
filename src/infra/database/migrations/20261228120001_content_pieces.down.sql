DROP INDEX IF EXISTS idx_posts_adapted_from_version;
DROP INDEX IF EXISTS idx_posts_piece;
ALTER TABLE posts DROP COLUMN IF EXISTS adapted_from_version_id;
ALTER TABLE posts DROP COLUMN IF EXISTS piece_id;
DROP TABLE IF EXISTS content_pieces;
