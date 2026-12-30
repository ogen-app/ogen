DROP TRIGGER IF EXISTS accounts_email_contact ON accounts;
DROP FUNCTION IF EXISTS accounts_sync_email_contact();
DROP FUNCTION IF EXISTS email_contacts_absorb(TEXT, TEXT);
DROP FUNCTION IF EXISTS email_contacts_stricter(JSONB, JSONB);
DROP INDEX IF EXISTS idx_email_logs_contact_created;
ALTER TABLE email_logs DROP COLUMN IF EXISTS topic, DROP COLUMN IF EXISTS contact_id;
DROP TABLE IF EXISTS email_contacts;
DROP TABLE IF EXISTS email_topics;
