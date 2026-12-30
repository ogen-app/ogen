-- Put the account trigger back to not knowing about lists before the
-- membership table goes.
CREATE OR REPLACE FUNCTION accounts_sync_email_contact() RETURNS trigger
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
        UPDATE email_logs SET contact_id = v_own.id WHERE contact_id = v_other.id;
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

DROP TABLE IF EXISTS email_audience_members;
DROP TABLE IF EXISTS email_audiences;
