-- How many posts each workspace has deleted. The posts_total cap is a
-- lifetime total, deleted posts included, and a post delete removes its row,
-- so a workspace's posts so far are its posts plus this count. A
-- statement-level trigger keeps it for every delete path (a post, a
-- campaign's posts, a plan's drafts replaced).
CREATE TABLE tenant_post_counts (
    tenant_id TEXT   PRIMARY KEY REFERENCES tenants (id) ON DELETE CASCADE,
    deleted   BIGINT NOT NULL DEFAULT 0
);

CREATE FUNCTION posts_count_deleted() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO tenant_post_counts (tenant_id, deleted)
    SELECT tenant_id, count(*)
    FROM gone
    GROUP BY tenant_id
    ON CONFLICT (tenant_id) DO UPDATE SET deleted = tenant_post_counts.deleted + excluded.deleted;
    RETURN NULL;
END;
$$;

CREATE TRIGGER posts_count_deleted
    AFTER DELETE ON posts
    REFERENCING OLD TABLE AS gone
    FOR EACH STATEMENT
    EXECUTE FUNCTION posts_count_deleted();
