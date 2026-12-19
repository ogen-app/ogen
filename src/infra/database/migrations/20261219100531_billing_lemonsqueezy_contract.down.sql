-- Restores the Lemon Squeezy schema, not its data: the variant mappings come
-- back empty and the deleted secrets are not restored.

ALTER TABLE billing_webhook_events ADD CONSTRAINT billing_webhook_events_body_sha256_key UNIQUE (body_sha256);

CREATE TABLE billing_variant_mappings (
    tier_version_price_id TEXT        NOT NULL REFERENCES tenant_tier_version_prices (id) ON DELETE CASCADE,
    test_mode             BOOLEAN     NOT NULL,
    variant_id            TEXT        NOT NULL CHECK (length(variant_id) > 0),
    updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_by            TEXT        NOT NULL,
    reason                TEXT        NOT NULL DEFAULT '',
    PRIMARY KEY (tier_version_price_id, test_mode),
    CONSTRAINT uq_billing_variant_mappings_variant UNIQUE (variant_id, test_mode)
);

ALTER TABLE billing_payments ADD COLUMN provider_variant_id TEXT NOT NULL DEFAULT '';
UPDATE billing_payments SET provider_variant_id = provider_product_id WHERE length(provider_product_id) > 0;

ALTER TABLE billing_subscriptions ADD COLUMN provider_variant_id TEXT NOT NULL DEFAULT '';
UPDATE billing_subscriptions SET provider_variant_id = provider_product_id WHERE length(provider_product_id) > 0;
