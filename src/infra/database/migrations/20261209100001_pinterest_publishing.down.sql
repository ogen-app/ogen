UPDATE platforms
SET text_constraints = text_constraints - 'requires_title' - 'destination_link'
WHERE zernio_id = 'pinterest';
