-- engagement_rate used to hold Zernio's own figure: a percentage over the first
-- non-zero of impressions/reach/views. Every reader treats it as interactions
-- (likes + comments + shares) ÷ reach as a fraction, 0 when reach is 0, and the
-- server now computes it that way on write (models.EngagementRate). Recompute
-- the stored rows so history uses the same unit as new rows.
--
-- Idempotent: every value is derived from counts on the same row. float8
-- division matches Go's float64, so the refresh's change detection sees no
-- difference on the first check after this runs and writes no extra snapshot.
--
-- post_analytics_snapshots is a compressed hypertable where TimescaleDB is
-- available. TimescaleDB 2.11+ updates compressed chunks in place, so there is
-- no manual decompress step; the table keeps 90 days and is small.

-- 1. Current rows: the aggregate column.
UPDATE post_analytics_current
SET engagement_rate = CASE WHEN reach > 0
    THEN (likes + comments + shares)::float8 / reach
    ELSE 0 END;

-- 2. Current rows: each per-platform entry's own rate, from that entry's counts.
-- Order is kept; an entry without an analytics object is left as it is.
UPDATE post_analytics_current pa
SET platform_analytics = (
    SELECT COALESCE(jsonb_agg(
        CASE WHEN jsonb_typeof(e -> 'analytics') = 'object'
            THEN jsonb_set(e, '{analytics,engagement_rate}', to_jsonb(
                CASE WHEN COALESCE((e -> 'analytics' ->> 'reach')::bigint, 0) > 0
                    THEN (COALESCE((e -> 'analytics' ->> 'likes')::bigint, 0)
                        + COALESCE((e -> 'analytics' ->> 'comments')::bigint, 0)
                        + COALESCE((e -> 'analytics' ->> 'shares')::bigint, 0))::float8
                        / (e -> 'analytics' ->> 'reach')::bigint
                    ELSE 0::float8 END))
            ELSE e END
        ORDER BY ord), '[]'::jsonb)
    FROM jsonb_array_elements(pa.platform_analytics) WITH ORDINALITY AS t(e, ord)
)
WHERE jsonb_typeof(pa.platform_analytics) = 'array'
  AND jsonb_array_length(pa.platform_analytics) > 0;

-- 3. History.
UPDATE post_analytics_snapshots
SET engagement_rate = CASE WHEN reach > 0
    THEN (likes + comments + shares)::float8 / reach
    ELSE 0 END;
