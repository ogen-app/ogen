-- Marketing contacts and topics. Every account is a contact; imports add
-- contacts with no account. A contact chooses per topic, and a marketing send
-- that names a topic goes out only when the topic is on for the contact.

-- Topics a contact can turn on or off. subscribe_new is whether a contact who
-- never chose is subscribed; it is fixed once the topic exists, because
-- changing it would flip everyone who never chose.
CREATE TABLE email_topics (
    key           TEXT        PRIMARY KEY,
    name          TEXT        NOT NULL,
    description   TEXT        NOT NULL DEFAULT '',
    subscribe_new BOOLEAN     NOT NULL DEFAULT FALSE,
    position      INTEGER     NOT NULL DEFAULT 0,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    archived_at   TIMESTAMPTZ
);

INSERT INTO email_topics (key, name, description, subscribe_new, position) VALUES
    ('product_updates', 'Product updates', 'New features and improvements in Ogen.', TRUE, 1),
    ('tips_onboarding', 'Tips & onboarding', 'Help getting started and making the most of Ogen.', TRUE, 2),
    ('offers_events', 'Offers & events', 'Discounts, webinars and events.', FALSE, 3);

-- One contact per address. email is stored normalised (trimmed, lower case),
-- the form email_suppressions keys on. topics maps a topic key to the
-- contact's choice: {"on", "source", "at", "by"?, "email_log_id"?}; a key with
-- no entry falls back to the topic's subscribe_new. confirmed_at NULL is an
-- import still waiting for its confirmation click.
CREATE TABLE email_contacts (
    id           TEXT        PRIMARY KEY,
    email        TEXT        NOT NULL,
    account_id   TEXT        UNIQUE REFERENCES accounts (id) ON DELETE SET NULL,
    name         TEXT        NOT NULL DEFAULT '',
    source       TEXT        NOT NULL CHECK (source IN ('account', 'import', 'manual')),
    consent      JSONB,
    confirmed_at TIMESTAMPTZ,
    topics       JSONB       NOT NULL DEFAULT '{}',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX idx_email_contacts_email ON email_contacts (lower(email));
CREATE INDEX idx_email_contacts_created ON email_contacts (created_at DESC, id DESC);

ALTER TABLE email_logs
    ADD COLUMN contact_id TEXT REFERENCES email_contacts (id) ON DELETE SET NULL,
    ADD COLUMN topic      TEXT;
CREATE INDEX idx_email_logs_contact_created ON email_logs (contact_id, created_at) WHERE contact_id IS NOT NULL;

-- email_contacts_stricter merges two topic maps: a choice only one side made
-- is kept, and where both chose, off wins. On a tie the first map's entry is
-- kept.
CREATE FUNCTION email_contacts_stricter(a JSONB, b JSONB) RETURNS JSONB
    LANGUAGE sql IMMUTABLE AS $$
    SELECT COALESCE(jsonb_object_agg(k,
        CASE
            WHEN a ? k AND b ? k AND NOT COALESCE((b -> k ->> 'on')::boolean, TRUE)
                AND COALESCE((a -> k ->> 'on')::boolean, TRUE) THEN b -> k
            WHEN a ? k THEN a -> k
            ELSE b -> k
        END), '{}'::jsonb)
    FROM (SELECT jsonb_object_keys(a) UNION SELECT jsonb_object_keys(b)) AS keys (k)
$$;

-- email_contacts_absorb moves what refers to contact p_from onto p_into,
-- before p_from is deleted in a merge.
CREATE FUNCTION email_contacts_absorb(p_into TEXT, p_from TEXT) RETURNS void
    LANGUAGE sql AS $$
    UPDATE email_logs SET contact_id = p_into WHERE contact_id = p_from;
$$;

-- An account's contact follows the account on every write path (signup,
-- invite accept, a member added by an owner, profile edits). A new account
-- takes over an imported contact at its address. An email change onto an
-- imported contact's address merges the two: the account's contact keeps its
-- id and the stricter topic choices, and takes the import's consent and logs.
-- An address held by another account's contact is left alone.
CREATE FUNCTION accounts_sync_email_contact() RETURNS trigger
    LANGUAGE plpgsql AS $$
DECLARE
    v_email TEXT := lower(btrim(NEW.email));
    v_own   email_contacts%ROWTYPE;
    v_other email_contacts%ROWTYPE;
BEGIN
    IF TG_OP = 'UPDATE' AND OLD.email IS NOT DISTINCT FROM NEW.email AND OLD.name IS NOT DISTINCT FROM NEW.name THEN
        RETURN NULL;
    END IF;
    SELECT * INTO v_own FROM email_contacts WHERE account_id = NEW.id FOR UPDATE;
    SELECT * INTO v_other FROM email_contacts
        WHERE lower(email) = v_email AND account_id IS DISTINCT FROM NEW.id FOR UPDATE;

    IF v_other.id IS NOT NULL AND v_other.account_id IS NOT NULL THEN
        RETURN NULL;
    END IF;

    IF v_own.id IS NULL THEN
        IF v_other.id IS NOT NULL THEN
            UPDATE email_contacts
               SET account_id = NEW.id, source = 'account', name = NEW.name,
                   confirmed_at = COALESCE(confirmed_at, clock_timestamp()), updated_at = clock_timestamp()
             WHERE id = v_other.id;
        ELSE
            INSERT INTO email_contacts (id, email, account_id, name, source, confirmed_at)
            VALUES ('ec' || substr(md5('email_contact:' || NEW.id), 1, 14), v_email, NEW.id, NEW.name,
                    'account', clock_timestamp());
        END IF;
        RETURN NULL;
    END IF;

    IF v_other.id IS NOT NULL THEN
        PERFORM email_contacts_absorb(v_own.id, v_other.id);
        DELETE FROM email_contacts WHERE id = v_other.id;
        v_own.topics := email_contacts_stricter(v_own.topics, v_other.topics);
        v_own.consent := COALESCE(v_own.consent, v_other.consent);
    END IF;

    UPDATE email_contacts
       SET email = v_email, name = NEW.name, topics = v_own.topics, consent = v_own.consent,
           updated_at = clock_timestamp()
     WHERE id = v_own.id;
    RETURN NULL;
END;
$$;

CREATE TRIGGER accounts_email_contact
    AFTER INSERT OR UPDATE OF email, name ON accounts
    FOR EACH ROW
    EXECUTE FUNCTION accounts_sync_email_contact();

-- Every existing account becomes a contact with no choices recorded, so the
-- topic defaults apply. A marketing suppression keeps an earlier unsubscribe
-- in force for every topic.
INSERT INTO email_contacts (id, email, account_id, name, source, confirmed_at, created_at)
SELECT DISTINCT ON (lower(btrim(a.email)))
       'ec' || substr(md5('email_contact:' || a.id), 1, 14), lower(btrim(a.email)), a.id, a.name,
       'account', a.created_at, a.created_at
  FROM accounts a
 ORDER BY lower(btrim(a.email)), a.created_at, a.id;
