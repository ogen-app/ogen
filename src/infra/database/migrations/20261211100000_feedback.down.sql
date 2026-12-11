ALTER TABLE pending_uploads DROP COLUMN IF EXISTS created_by, DROP COLUMN IF EXISTS content_type;
DROP TABLE IF EXISTS assistant_message_ratings;
DROP TABLE IF EXISTS feedback_settings;
DROP TABLE IF EXISTS feedback_prompt_states;
DROP TABLE IF EXISTS feedback_events;
DROP TABLE IF EXISTS feedback_messages;
DROP TABLE IF EXISTS feedback_attachments;
DROP TABLE IF EXISTS feedback;
