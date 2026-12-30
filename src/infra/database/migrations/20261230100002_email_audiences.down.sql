-- Put the merge helper back to not knowing about lists before the
-- membership table goes.
CREATE OR REPLACE FUNCTION email_contacts_absorb(p_into TEXT, p_from TEXT) RETURNS void
    LANGUAGE sql AS $$
    UPDATE email_logs SET contact_id = p_into WHERE contact_id = p_from;
$$;

DROP TABLE IF EXISTS email_audience_members;
DROP TABLE IF EXISTS email_audiences;
