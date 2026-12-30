DROP INDEX IF EXISTS idx_job_outbox_journey;
DROP INDEX IF EXISTS idx_email_logs_journey;
ALTER TABLE email_logs DROP COLUMN IF EXISTS journey_step, DROP COLUMN IF EXISTS journey_id;
DROP TABLE IF EXISTS email_journeys;
