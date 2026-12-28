-- Turns today's clone chains into sets. A post counts as cloned from its
-- source only while the source exists and is in the same campaign, so a
-- dangling or cross-campaign cloned_from_post_id is not an edge. Each tree of
-- edges becomes one set with its root as the original; a branching tree is
-- one set.
--
-- Members start untracked (adapted_from_version_id NULL): a plain save writes
-- no version, so no stored version reliably holds the text a clone was made
-- from. Every write skips rows already set, so a rerun changes nothing.
DO $$
BEGIN
    DROP TABLE IF EXISTS content_piece_trees;
    CREATE TEMP TABLE content_piece_trees (
        post_id TEXT PRIMARY KEY,
        root_id TEXT NOT NULL
    ) ON COMMIT DROP;

    -- Every post has at most one source, so each component is a tree. A
    -- malformed cycle has no root and is never reached.
    WITH RECURSIVE edges AS (
        SELECT c.id AS child_id, s.id AS source_id
        FROM posts c
        JOIN posts s ON s.id = c.cloned_from_post_id
            AND s.campaign_id = c.campaign_id
            AND s.tenant_id = c.tenant_id
        WHERE c.cloned_from_post_id IS NOT NULL
          AND c.id <> s.id
    ),
    roots AS (
        SELECT DISTINCT e.source_id AS id
        FROM edges e
        WHERE NOT EXISTS (SELECT 1 FROM edges up WHERE up.child_id = e.source_id)
    ),
    tree AS (
        SELECT r.id AS post_id, r.id AS root_id FROM roots r
        UNION ALL
        SELECT e.child_id, t.root_id
        FROM edges e
        JOIN tree t ON e.source_id = t.post_id
    )
    INSERT INTO content_piece_trees (post_id, root_id)
    SELECT post_id, root_id FROM tree;

    INSERT INTO content_pieces (id, tenant_id, campaign_id, original_post_id, idea_id, created_at, updated_at)
    SELECT 'pc' || substr(md5('content_piece:' || p.id), 1, 14),
           p.tenant_id,
           p.campaign_id,
           p.id,
           (SELECT pi.idea_id FROM post_ideas pi
            WHERE pi.post_id = p.id
            ORDER BY pi.position, pi.idea_id
            LIMIT 1),
           p.created_at,
           now()
    FROM posts p
    WHERE p.id IN (SELECT root_id FROM content_piece_trees)
      AND p.piece_id IS NULL
    ON CONFLICT DO NOTHING;

    UPDATE posts po
    SET piece_id = cp.id
    FROM content_piece_trees t
    JOIN content_pieces cp ON cp.original_post_id = t.root_id
    WHERE po.id = t.post_id
      AND po.piece_id IS NULL;
END $$;
