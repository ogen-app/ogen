-- A reply Harbor posted silently: saved for the tester to read, but never
-- announced, so the unread-reply email skips it too.
ALTER TABLE feedback_messages
    ADD COLUMN silent BOOLEAN NOT NULL DEFAULT false;
