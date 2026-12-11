-- In-app feedback: what a user sends (a bug, idea, question or praise), the
-- files they attach, the Ogen team's replies and status changes, the one-tap
-- prompts, and thumbs on Assistant answers.
--
-- A feedback row belongs to the account that sent it, in that workspace:
-- removing someone from a workspace deletes their users row, so user_id is
-- SET NULL and the author's name and email are kept on the row. Re-added, the
-- same account sees its items again.
--
-- number is the platform-wide display number, shown as FB-<number> in Ogen,
-- Harbor, Linear and email. activity_at is the last public activity (created,
-- an admin reply, a status change): the list is ordered by it, and an item is
-- unread while it is later than tester_seen_at.
CREATE TABLE feedback (
    id                   TEXT PRIMARY KEY,
    number               BIGSERIAL   NOT NULL UNIQUE,
    tenant_id            TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    account_id           TEXT        NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    user_id              TEXT        REFERENCES users (id) ON DELETE SET NULL,
    author_name          TEXT        NOT NULL DEFAULT '',
    author_email         TEXT        NOT NULL DEFAULT '',
    type                 TEXT        NOT NULL CHECK (type IN ('bug', 'idea', 'question', 'praise')),
    source               TEXT        NOT NULL DEFAULT 'form' CHECK (source IN ('form', 'prompt', 'assistant')),
    message              TEXT        NOT NULL,
    details              JSONB       NOT NULL DEFAULT '{}'::jsonb,
    rating               SMALLINT    CHECK (rating BETWEEN 1 AND 5),
    context              JSONB       NOT NULL DEFAULT '{}'::jsonb,
    prompt_key           TEXT,
    assistant_message_id TEXT        REFERENCES assistant_messages (id) ON DELETE SET NULL,
    status               TEXT        NOT NULL DEFAULT 'new'
        CHECK (status IN ('new', 'in_review', 'backlog', 'in_development', 'done', 'rejected', 'duplicate')),
    merged_into_id       TEXT        REFERENCES feedback (id) ON DELETE SET NULL,
    activity_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    tester_seen_at       TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_feedback_mine ON feedback (tenant_id, account_id, activity_at DESC, id DESC);
CREATE INDEX idx_feedback_inbox ON feedback (status, created_at DESC);
-- One report per Assistant answer and account: a repeated or concurrent down
-- vote updates it instead of sending another.
CREATE UNIQUE INDEX feedback_assistant_report_key ON feedback (assistant_message_id, account_id)
    WHERE assistant_message_id IS NOT NULL;

-- A file attached to feedback. It is inserted when its upload is finalized,
-- unbound (feedback_id NULL), and bound when the feedback is sent. purged_at is
-- set when retention deletes the object; the row stays so Harbor can say so.
CREATE TABLE feedback_attachments (
    id          TEXT PRIMARY KEY,
    tenant_id   TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    feedback_id TEXT        REFERENCES feedback (id) ON DELETE CASCADE,
    account_id  TEXT        NOT NULL REFERENCES accounts (id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL CHECK (kind IN ('image', 'video', 'file')),
    name        TEXT        NOT NULL,
    mime_type   TEXT        NOT NULL,
    size_bytes  BIGINT      NOT NULL,
    s3_key      TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    purged_at   TIMESTAMPTZ
);
CREATE INDEX idx_feedback_attachments_feedback ON feedback_attachments (feedback_id);
CREATE INDEX idx_feedback_attachments_unbound ON feedback_attachments (created_at) WHERE feedback_id IS NULL;
CREATE INDEX idx_feedback_attachments_live ON feedback_attachments (created_at) WHERE purged_at IS NULL;

-- A reply from the Ogen team, or an internal note (internal = true) the tester
-- never sees. author_label is how the tester sees the author ("Name · Ogen
-- team"); author is the admin's identity in Harbor.
CREATE TABLE feedback_messages (
    id           TEXT PRIMARY KEY,
    tenant_id    TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    feedback_id  TEXT        NOT NULL REFERENCES feedback (id) ON DELETE CASCADE,
    body         TEXT        NOT NULL,
    internal     BOOLEAN     NOT NULL DEFAULT false,
    author       TEXT        NOT NULL DEFAULT '',
    author_label TEXT        NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_feedback_messages_feedback ON feedback_messages (feedback_id, created_at);

-- The history of an item: status changes (kind 'status', from/to) and the
-- admin-only changes Harbor shows (assignee, tags, merges). Testers see only
-- the status kind.
CREATE TABLE feedback_events (
    id          TEXT PRIMARY KEY,
    tenant_id   TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    feedback_id TEXT        NOT NULL REFERENCES feedback (id) ON DELETE CASCADE,
    kind        TEXT        NOT NULL,
    from_status TEXT        NOT NULL DEFAULT '',
    to_status   TEXT        NOT NULL DEFAULT '',
    reason      TEXT        NOT NULL DEFAULT '',
    actor       TEXT        NOT NULL DEFAULT '',
    payload     JSONB       NOT NULL DEFAULT '{}'::jsonb,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_feedback_events_feedback ON feedback_events (feedback_id, created_at);

-- One row per user and prompt: when it was shown, dismissed or answered.
CREATE TABLE feedback_prompt_states (
    tenant_id    TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    user_id      TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    key          TEXT        NOT NULL,
    shown_at     TIMESTAMPTZ,
    dismissed_at TIMESTAMPTZ,
    answered_at  TIMESTAMPTZ,
    PRIMARY KEY (user_id, key)
);

-- The platform's feedback settings: a single row, edited from Harbor.
CREATE TABLE feedback_settings (
    id                        BOOLEAN PRIMARY KEY DEFAULT true CHECK (id),
    prompts                   JSONB       NOT NULL DEFAULT '{}'::jsonb,
    assistant_thumbs          BOOLEAN     NOT NULL DEFAULT true,
    attachment_retention_days INTEGER     NOT NULL DEFAULT 180 CHECK (attachment_retention_days > 0),
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT now()
);
INSERT INTO feedback_settings (id, prompts)
VALUES (true, '{"first_post": true, "first_campaign": true, "day_14": false}'::jsonb);

-- A user's thumbs up or down on an Assistant answer. A down vote with reasons
-- or a comment creates feedback, linked by feedback_id.
CREATE TABLE assistant_message_ratings (
    tenant_id   TEXT        NOT NULL REFERENCES tenants (id) ON DELETE CASCADE,
    message_id  TEXT        NOT NULL REFERENCES assistant_messages (id) ON DELETE CASCADE,
    user_id     TEXT        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    value       TEXT        NOT NULL CHECK (value IN ('up', 'down')),
    reasons     JSONB       NOT NULL DEFAULT '[]'::jsonb,
    comment     TEXT        NOT NULL DEFAULT '',
    feedback_id TEXT        REFERENCES feedback (id) ON DELETE SET NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (message_id, user_id)
);

-- Who presigned an upload and the content type it declared. A feedback upload
-- belongs to no post, so finalize checks the caller against created_by
-- instead, and reads the file's kind from content_type (the presigned PUT is
-- signed for it). SET NULL keeps the row for the sweep, which deletes the
-- object.
ALTER TABLE pending_uploads
    ADD COLUMN created_by   TEXT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN content_type TEXT NOT NULL DEFAULT '';
