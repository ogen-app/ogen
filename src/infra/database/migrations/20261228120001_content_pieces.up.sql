-- A content piece (a "set" on screen) is an original post plus the posts
-- adapted from it for other platforms or accounts, in one campaign. A post is
-- in at most one set (posts.piece_id), and the original of at most one
-- (original_post_id is UNIQUE). posts.cloned_from_post_id stays as provenance.
--
-- Deleting the original dissolves its set through the cascade, until a delete
-- hands the role over to another member first.
CREATE TABLE content_pieces (
    id               TEXT        PRIMARY KEY,
    tenant_id        TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    campaign_id      TEXT        NOT NULL REFERENCES campaigns (id) ON DELETE CASCADE,
    original_post_id TEXT        NOT NULL UNIQUE REFERENCES posts (id) ON DELETE CASCADE,
    idea_id          TEXT        REFERENCES ideas (id) ON DELETE SET NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_content_pieces_campaign ON content_pieces (campaign_id);
CREATE INDEX idx_content_pieces_idea ON content_pieces (idea_id) WHERE idea_id IS NOT NULL;

-- adapted_from_version_id is the version of the original an adaptation was
-- made from, or last brought in step with; NULL means not tracked.
ALTER TABLE posts ADD COLUMN piece_id TEXT REFERENCES content_pieces (id) ON DELETE SET NULL;
ALTER TABLE posts ADD COLUMN adapted_from_version_id TEXT REFERENCES post_versions (id) ON DELETE SET NULL;
CREATE INDEX idx_posts_piece ON posts (piece_id) WHERE piece_id IS NOT NULL;
-- Deleting a post deletes its versions; without this index each one scans posts.
CREATE INDEX idx_posts_adapted_from_version ON posts (adapted_from_version_id) WHERE adapted_from_version_id IS NOT NULL;
