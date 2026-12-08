-- Pinterest publishes the post title as the pin title and takes a destination
-- link in its own field, so a pin needs a title and its link isn't appended to
-- the description. A pin's board, cover and AI label live in
-- posts.platform_options (added for Telegram).
UPDATE platforms
SET text_constraints = text_constraints
        || '{"requires_title": true, "destination_link": true}'::jsonb
WHERE zernio_id = 'pinterest';
