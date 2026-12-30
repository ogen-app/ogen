-- Journeys: automated email sequences, such as the onboarding emails a new
-- workspace owner gets. Steps chain: each step's job reads the journey again
-- when it comes due, then schedules the next step, so there is no enrolment
-- table. versions holds every saved version:
-- [{"version", "created_at", "created_by", "steps": [{"uid", "template_key",
--   "wait": {"days", "hours"}, "window": {"from", "to"}, "skip": [{"rule",
--   "params"}], "topic"}]}]
-- and current_version names the one scheduled steps are resolved against.
CREATE TABLE email_journeys (
    id              TEXT        PRIMARY KEY,
    key             TEXT        NOT NULL UNIQUE,
    name            TEXT        NOT NULL,
    description     TEXT        NOT NULL DEFAULT '',
    trigger         TEXT        NOT NULL CHECK (trigger IN ('workspace_created')),
    status          TEXT        NOT NULL DEFAULT 'draft' CHECK (status IN ('draft', 'live', 'paused', 'archived')),
    current_version INTEGER     NOT NULL DEFAULT 0,
    versions        JSONB       NOT NULL DEFAULT '[]',
    created_by      TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_email_journeys_trigger ON email_journeys (trigger) WHERE status IN ('live', 'paused');

-- A journey email's log row names its journey and step uid, for the
-- journey's numbers and people.
ALTER TABLE email_logs
    ADD COLUMN journey_id   TEXT REFERENCES email_journeys (id) ON DELETE SET NULL,
    ADD COLUMN journey_step TEXT;
CREATE INDEX idx_email_logs_journey ON email_logs (journey_id, journey_step) WHERE journey_id IS NOT NULL;

-- A scheduled journey step is an outbox row keyed journey:<journey>:<step>:<user>
-- until its email is logged; the journey's waiting people are read from them.
CREATE INDEX idx_job_outbox_journey ON job_outbox (dedupe_key text_pattern_ops) WHERE dedupe_key LIKE 'journey:%';

-- The onboarding emails, as they were sent before journeys: welcome at once,
-- then the Tips & onboarding emails on days 2, 5 and 7.
INSERT INTO email_journeys (id, key, name, description, trigger, status, current_version, versions, created_by)
VALUES ('ej-onboarding', 'onboarding', 'Onboarding', 'Emails a new workspace owner gets in their first week.',
        'workspace_created', 'live', 1, jsonb_build_array(jsonb_build_object(
            'version', 1, 'created_at', now(), 'created_by', 'system',
            'steps', jsonb_build_array(
                jsonb_build_object('uid', 's-welcome', 'template_key', 'welcome', 'wait', jsonb_build_object('days', 0, 'hours', 0), 'skip', '[]'::jsonb, 'topic', ''),
                jsonb_build_object('uid', 's-day2', 'template_key', 'drip_day2', 'wait', jsonb_build_object('days', 2, 'hours', 0), 'skip', '[]'::jsonb, 'topic', 'tips_onboarding'),
                jsonb_build_object('uid', 's-day5', 'template_key', 'drip_day5', 'wait', jsonb_build_object('days', 3, 'hours', 0), 'skip', '[]'::jsonb, 'topic', 'tips_onboarding'),
                jsonb_build_object('uid', 's-day7', 'template_key', 'drip_day7', 'wait', jsonb_build_object('days', 2, 'hours', 0), 'skip', '[]'::jsonb, 'topic', 'tips_onboarding')))),
        'system');
