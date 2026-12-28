-- No-op: the content_pieces down migration drops the sets with the table, and
-- clearing them here would also wipe sets made after the backfill.
SELECT 1;
