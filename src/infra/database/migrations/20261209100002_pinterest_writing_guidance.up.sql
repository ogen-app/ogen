-- The writing flows (draft_post, post_quality, content_plan, the post
-- assistant) read a platform's constraints prose as its writing guidance.
-- Pinterest works like a visual search engine, so its guidance is about
-- search, the click and spacing pins of one link.
UPDATE platforms
SET constraints = 'Single image or video pins (no carousels), tall 2:3 images work best. '
    || 'The title (up to 100 characters) is published and searched: lead with the words people search for, plain and specific. '
    || 'The description (up to 800 characters) is plain text: say what the pin offers and who it is for, work in the keywords naturally, '
    || 'and end with a reason to click through to the link. No hashtags, no emoji strings, no "link in bio". '
    || 'Several pins for one link are normal, each with its own image and title; space them at least 2 days apart. '
    || 'Every pin goes to a board.'
WHERE zernio_id = 'pinterest';
