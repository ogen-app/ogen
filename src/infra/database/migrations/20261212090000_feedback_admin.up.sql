-- The admin side of feedback: what Harbor's inbox writes and filters on.
--
-- On feedback:
--   assignee_email          the Harbor admin on it; NULL = unassigned.
--   closed_at               set while done, rejected or duplicate.
--   first_reply_at          the first public reply, for "median first reply".
--   status_changed_by_kind  who moved the status last: admin | linear | system.
--                           A Linear-driven move is skipped after an admin's.
--   status_changed_at       when.
--   reply_email_sent_at     the last "the Ogen team replied" email; the sweep
--                           sends one when a later reply goes unseen for 24 h.
ALTER TABLE feedback
    ADD COLUMN assignee_email         TEXT,
    ADD COLUMN closed_at              TIMESTAMPTZ,
    ADD COLUMN first_reply_at         TIMESTAMPTZ,
    ADD COLUMN status_changed_by_kind TEXT NOT NULL DEFAULT '',
    ADD COLUMN status_changed_at      TIMESTAMPTZ,
    ADD COLUMN reply_email_sent_at    TIMESTAMPTZ;

CREATE INDEX idx_feedback_received ON feedback (created_at, id);
CREATE INDEX idx_feedback_tenant_created ON feedback (tenant_id, created_at);
CREATE INDEX idx_feedback_assignee ON feedback (assignee_email) WHERE assignee_email IS NOT NULL;
CREATE INDEX idx_feedback_merged_into ON feedback (merged_into_id) WHERE merged_into_id IS NOT NULL;

-- Who made a change: actor (existing) is their email, actor_kind admin |
-- linear | system, actor_name what Harbor shows.
ALTER TABLE feedback_events
    ADD COLUMN actor_kind TEXT NOT NULL DEFAULT '',
    ADD COLUMN actor_name TEXT NOT NULL DEFAULT '';

-- A message's author: author (existing) is their email, author_name their
-- name. edited_at is set by an edit, allowed within 5 minutes.
ALTER TABLE feedback_messages
    ADD COLUMN author_name TEXT NOT NULL DEFAULT '',
    ADD COLUMN edited_at   TIMESTAMPTZ;

-- How a reply is signed for the tester; {first_name} is the admin's.
ALTER TABLE feedback_settings
    ADD COLUMN sign_as TEXT NOT NULL DEFAULT '{first_name} · Ogen team';

CREATE TABLE feedback_tags (
    feedback_id TEXT NOT NULL REFERENCES feedback (id) ON DELETE CASCADE,
    tenant_id   TEXT NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    tag         TEXT NOT NULL,
    PRIMARY KEY (feedback_id, tag)
);
CREATE INDEX idx_feedback_tags_tag ON feedback_tags (tag);

-- The Linear issues an item is linked to, as Harbor last saw them. Ogen
-- never calls Linear; Harbor writes this snapshot so the inbox can filter.
CREATE TABLE feedback_issue_links (
    feedback_id TEXT        NOT NULL REFERENCES feedback (id) ON DELETE CASCADE,
    tenant_id   TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    provider    TEXT        NOT NULL DEFAULT 'linear',
    issue_id    TEXT        NOT NULL,
    key         TEXT        NOT NULL,
    url         TEXT        NOT NULL DEFAULT '',
    title       TEXT        NOT NULL DEFAULT '',
    state_type  TEXT        NOT NULL DEFAULT '',
    state_name  TEXT        NOT NULL DEFAULT '',
    synced_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (feedback_id, issue_id)
);
CREATE INDEX idx_feedback_issue_links_key ON feedback_issue_links (key);
