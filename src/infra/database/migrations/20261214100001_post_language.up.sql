ALTER TABLE posts
    ADD COLUMN language TEXT NOT NULL DEFAULT '',
    ADD COLUMN language_kept TEXT NOT NULL DEFAULT '';

-- A post written before this column existed is taken to be in its campaign's
-- language; Post quality corrects it on the next assessment.
UPDATE posts p
SET language = c.language
FROM campaigns c
WHERE p.campaign_id = c.id
  AND length(c.language) > 0;
