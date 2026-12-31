-- Marketing broadcasts: one-off sends to an audience as a topic, written in
-- Harbor's BlockNote editor and rendered by ogen. content is the BlockNote
-- document (a JSON array of blocks); content_version is its schema version.
-- outbox_id is the job_outbox row of the first dispatch page and names the
-- run: a cancel clears it, so a page of a cancelled run does nothing.
-- dispatched counts the emails the dispatch queued, page by page.
-- page_cursor and page_contacts are the latest page: the cursor it started
-- after and the contacts it queued, so a page that runs again queues the same
-- contacts and isn't counted twice. reach_at_send is the audience's reach when the send
-- started: who it left out, by reason, which no email log records.
-- test_sends numbers the test emails, whose idempotency keys must differ.
CREATE TABLE email_broadcasts (
    id              TEXT        PRIMARY KEY,
    name            TEXT        NOT NULL,
    label           TEXT        NOT NULL DEFAULT '',
    subject         TEXT        NOT NULL DEFAULT '',
    preview_text    TEXT        NOT NULL DEFAULT '',
    from_name       TEXT        NOT NULL DEFAULT '',
    reply_to        TEXT        NOT NULL DEFAULT '',
    topic           TEXT        REFERENCES email_topics (key),
    audience_id     TEXT        REFERENCES email_audiences (id) ON DELETE SET NULL,
    content         JSONB       NOT NULL DEFAULT '[]',
    content_version INTEGER     NOT NULL DEFAULT 1,
    release_number  INTEGER,
    status          TEXT        NOT NULL DEFAULT 'draft'
        CHECK (status IN ('draft', 'scheduled', 'sending', 'sent', 'stopped')),
    scheduled_at    TIMESTAMPTZ,
    started_at      TIMESTAMPTZ,
    finished_at     TIMESTAMPTZ,
    outbox_id       TEXT,
    dispatched      INTEGER     NOT NULL DEFAULT 0,
    page_cursor     TEXT,
    page_contacts   JSONB,
    reach_at_send   JSONB,
    test_sends      INTEGER     NOT NULL DEFAULT 0,
    created_by      TEXT        NOT NULL DEFAULT '',
    updated_by      TEXT        NOT NULL DEFAULT '',
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_email_broadcasts_created ON email_broadcasts (created_at DESC, id DESC);
CREATE INDEX idx_email_broadcasts_topic_started ON email_broadcasts (topic, started_at DESC) WHERE started_at IS NOT NULL;

-- Groups of blocks the team reuses. A broadcast gets a copy, whose first
-- block's props carry savedFrom.
CREATE TABLE email_saved_blocks (
    id          TEXT        PRIMARY KEY,
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    blocks      JSONB       NOT NULL,
    created_by  TEXT        NOT NULL DEFAULT '',
    updated_by  TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The image library: files on the public, permanent email image host, one per
-- content hash.
CREATE TABLE email_images (
    id           TEXT        PRIMARY KEY,
    sha256       TEXT        NOT NULL UNIQUE,
    storage_key  TEXT        NOT NULL,
    url          TEXT        NOT NULL,
    width        INTEGER     NOT NULL,
    height       INTEGER     NOT NULL,
    bytes        INTEGER     NOT NULL,
    content_type TEXT        NOT NULL,
    alt          TEXT        NOT NULL DEFAULT '',
    uploaded_by  TEXT        NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_email_images_created ON email_images (created_at DESC, id DESC);

-- A broadcast's emails. Test sends carry no broadcast, so they never count in
-- its report.
ALTER TABLE email_logs
    ADD COLUMN broadcast_id TEXT REFERENCES email_broadcasts (id) ON DELETE SET NULL;
CREATE INDEX idx_email_logs_broadcast_status ON email_logs (broadcast_id, status) WHERE broadcast_id IS NOT NULL;
CREATE INDEX idx_email_logs_broadcast_created ON email_logs (created_at DESC, id DESC) WHERE broadcast_id IS NOT NULL;
