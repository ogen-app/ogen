-- Marketing audiences: static lists, lists synced from a tenant group, and
-- segments defined by rules. A synced list's members are computed from the
-- group at read time, so it never holds rows of its own. A segment's rules are
-- {"match": "all"|"any", "conditions": [{"field", "op", "values"}]}.
CREATE TABLE email_audiences (
    id         TEXT        PRIMARY KEY,
    name       TEXT        NOT NULL,
    kind       TEXT        NOT NULL CHECK (kind IN ('list', 'segment')),
    rules      JSONB,
    -- A deleted group leaves its list static and empty rather than deleting
    -- it out from under whatever uses it.
    group_id   TEXT        REFERENCES tenant_groups (id) ON DELETE SET NULL,
    created_by TEXT        NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((kind = 'segment') = (rules IS NOT NULL)),
    CHECK (kind = 'list' OR group_id IS NULL)
);

CREATE TABLE email_audience_members (
    audience_id TEXT        NOT NULL REFERENCES email_audiences (id) ON DELETE CASCADE,
    contact_id  TEXT        NOT NULL REFERENCES email_contacts (id) ON DELETE CASCADE,
    added_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    added_by    TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (audience_id, contact_id)
);
CREATE INDEX idx_email_audience_members_contact ON email_audience_members (contact_id);

-- A contact merge now also carries the absorbed contact's list memberships
-- over to the account's contact.
CREATE OR REPLACE FUNCTION email_contacts_absorb(p_into TEXT, p_from TEXT) RETURNS void
    LANGUAGE sql AS $$
    UPDATE email_logs SET contact_id = p_into WHERE contact_id = p_from;
    INSERT INTO email_audience_members (audience_id, contact_id, added_at, added_by)
    SELECT audience_id, p_into, added_at, added_by FROM email_audience_members WHERE contact_id = p_from
    ON CONFLICT DO NOTHING;
$$;
