-- Drops what only Lemon Squeezy, the provider before Polar, used. The Polar
-- release before this one stopped reading all of it, so nothing that runs now
-- needs it; a build from before that release no longer runs on this schema.
--
-- Lemon Squeezy rows stay in billing_subscriptions, billing_payments and
-- billing_webhook_events as history, keyed by provider_product_id like Polar's.

-- A row written by a build older than the Polar release has only the variant
-- id; carry it over before the column goes.
UPDATE billing_subscriptions SET provider_product_id = provider_variant_id WHERE length(provider_product_id) = 0;
ALTER TABLE billing_subscriptions DROP COLUMN provider_variant_id;

UPDATE billing_payments SET provider_product_id = provider_variant_id WHERE length(provider_product_id) = 0;
ALTER TABLE billing_payments DROP COLUMN provider_variant_id;

-- Lemon Squeezy variant mappings. Polar products are mapped in
-- billing_product_mappings.
DROP TABLE billing_variant_mappings;

-- Webhooks dedupe on the provider's event id. The body hash stays as a record
-- of what was received.
ALTER TABLE billing_webhook_events DROP CONSTRAINT billing_webhook_events_body_sha256_key;

DELETE FROM secret WHERE name IN ('lemonsqueezy_api_key', 'lemonsqueezy_webhook_secret', 'lemonsqueezy_api_key_live');
