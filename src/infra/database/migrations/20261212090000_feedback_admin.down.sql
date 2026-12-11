DROP TABLE IF EXISTS feedback_issue_links;
DROP TABLE IF EXISTS feedback_tags;
ALTER TABLE feedback_settings DROP COLUMN IF EXISTS sign_as;
ALTER TABLE feedback_messages DROP COLUMN IF EXISTS author_name, DROP COLUMN IF EXISTS edited_at;
ALTER TABLE feedback_events DROP COLUMN IF EXISTS actor_kind, DROP COLUMN IF EXISTS actor_name;
DROP INDEX IF EXISTS idx_feedback_merged_into;
DROP INDEX IF EXISTS idx_feedback_assignee;
DROP INDEX IF EXISTS idx_feedback_tenant_created;
DROP INDEX IF EXISTS idx_feedback_received;
ALTER TABLE feedback
    DROP COLUMN IF EXISTS assignee_email,
    DROP COLUMN IF EXISTS closed_at,
    DROP COLUMN IF EXISTS first_reply_at,
    DROP COLUMN IF EXISTS status_changed_by_kind,
    DROP COLUMN IF EXISTS status_changed_at,
    DROP COLUMN IF EXISTS reply_email_sent_at;
