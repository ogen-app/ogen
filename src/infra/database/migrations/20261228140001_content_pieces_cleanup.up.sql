-- Mends the sets left before posts left their set on a campaign move or a
-- delete: until then reads hid such rows, which reads no longer do.
--
-- 1. A member whose campaign is not its set's leaves the set.
-- 2. A set whose original left that way (or is no longer its member) hands
--    the role to its earliest remaining member: by scheduled_at with no date
--    last, then created_at, then id. Its members' versions become NULL ("not
--    tracked"), as for backfilled members, since they were adapted from
--    another post.
-- 3. A set left with fewer than two posts is deleted, and its last post
--    leaves it.
--
-- Every step skips rows already mended, so a rerun changes nothing.
UPDATE posts p
SET piece_id = NULL, adapted_from_version_id = NULL
FROM content_pieces cp
WHERE p.piece_id = cp.id
  AND p.campaign_id <> cp.campaign_id;

UPDATE posts p
SET adapted_from_version_id = NULL
FROM content_pieces cp
WHERE p.piece_id = cp.id
  AND p.adapted_from_version_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM posts o WHERE o.id = cp.original_post_id AND o.piece_id = cp.id);

UPDATE content_pieces cp
SET original_post_id = heir.id,
    idea_id = (SELECT pi.idea_id FROM post_ideas pi
               WHERE pi.post_id = heir.id
               ORDER BY pi.position, pi.idea_id
               LIMIT 1),
    updated_at = now()
FROM (
    SELECT DISTINCT ON (m.piece_id) m.piece_id, m.id
    FROM posts m
    WHERE m.piece_id IS NOT NULL
    ORDER BY m.piece_id, m.scheduled_at ASC NULLS LAST, m.created_at, m.id
) heir
WHERE heir.piece_id = cp.id
  AND NOT EXISTS (SELECT 1 FROM posts o WHERE o.id = cp.original_post_id AND o.piece_id = cp.id);

UPDATE posts p
SET piece_id = NULL, adapted_from_version_id = NULL
WHERE p.piece_id IN (
    SELECT m.piece_id FROM posts m
    WHERE m.piece_id IS NOT NULL
    GROUP BY m.piece_id
    HAVING count(*) < 2
);

DELETE FROM content_pieces cp
WHERE NOT EXISTS (SELECT 1 FROM posts m WHERE m.piece_id = cp.id);
