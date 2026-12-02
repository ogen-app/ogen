-- A social account's picture was read from an `avatarUrl` key Zernio never
-- sends; the picture is `profilePicture` (CON-550). Every row's avatar_url is
-- therefore empty, and raw_json holds the whole Zernio payload, so the
-- picture is recovered from there instead of waiting for the next sync.
--
-- raw_json is TEXT. A row that does not parse is skipped rather than failing
-- the migration; the next reconcile fills it.
UPDATE social_accounts
SET avatar_url = raw_json::jsonb ->> 'profilePicture'
WHERE avatar_url = ''
  -- CASE, not AND: Postgres does not promise to test IS JSON before the cast.
  AND CASE WHEN raw_json IS JSON OBJECT
           THEN COALESCE(raw_json::jsonb ->> 'profilePicture', '') <> ''
           ELSE false
      END;
