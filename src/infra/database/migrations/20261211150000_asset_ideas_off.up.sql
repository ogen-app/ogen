-- An asset whose owner asked for no ideas: its analyses are skipped, so it
-- produces no new ideas. Ideas it already produced stay.
ALTER TABLE assets
    ADD COLUMN ideas_off BOOLEAN NOT NULL DEFAULT FALSE;
