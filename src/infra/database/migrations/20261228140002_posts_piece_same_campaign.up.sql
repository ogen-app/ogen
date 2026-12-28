-- A set is in one campaign. Moving a post to another campaign detaches it from
-- its set first, in the same transaction; a write that forgets to fails here
-- instead of splitting the set across campaigns.
CREATE FUNCTION posts_check_piece_same_campaign() RETURNS trigger
    LANGUAGE plpgsql AS
$$
BEGIN
    RAISE EXCEPTION 'post % is in set % and can''t move to another campaign until it leaves the set', NEW.id, NEW.piece_id
        USING ERRCODE = 'check_violation', CONSTRAINT = 'posts_piece_same_campaign';
END;
$$;

CREATE TRIGGER posts_piece_same_campaign
    BEFORE UPDATE OF campaign_id ON posts
    FOR EACH ROW
    WHEN (NEW.piece_id IS NOT NULL AND OLD.campaign_id IS DISTINCT FROM NEW.campaign_id)
    EXECUTE FUNCTION posts_check_piece_same_campaign();
