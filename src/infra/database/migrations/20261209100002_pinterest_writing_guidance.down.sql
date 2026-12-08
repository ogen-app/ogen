UPDATE platforms
SET constraints = 'single image or video pins (no carousels); titles up to 100 chars; descriptions up to 800 chars; every pin requires a board'
WHERE zernio_id = 'pinterest';
