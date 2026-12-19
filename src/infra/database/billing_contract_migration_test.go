package database

import "testing"

const (
	billingContractUp   = "migrations/20261219100531_billing_lemonsqueezy_contract.up.sql"
	billingContractDown = "migrations/20261219100531_billing_lemonsqueezy_contract.down.sql"
)

// TestBillingContractMigration steps the Lemon Squeezy contract down and back
// up over rows a pre-Polar build wrote: their variant id survives as the
// product id, and the dropped columns, table, uniqueness and secrets are gone.
func TestBillingContractMigration(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "billing_contract")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)
	q.execFile(billingContractDown)

	q.exec(`INSERT INTO billing_subscriptions (id, tenant_id, provider, provider_subscription_id, provider_variant_id, status, test_mode, provider_updated_at)
		VALUES ('bs1', 'default', 'lemonsqueezy', 'ls-1', '101', 'active', true, now())`)
	q.exec(`INSERT INTO billing_payments (id, provider, source, provider_id, kind, test_mode, provider_variant_id, currency,
		subtotal, discount, tax, total, refunded, fee, fee_is_estimated, status, occurred_at, provider_updated_at)
		VALUES ('bp1', 'lemonsqueezy', 'order', 'o1', 'order', true, '101', 'USD', 1, 0, 0, 1, 0, 0, true, 'paid', now(), now())`)
	q.exec(`INSERT INTO secret (name, ciphertext, nonce, wrapped_dek, dek_nonce, created_at, updated_at)
		VALUES ('lemonsqueezy_api_key', '\x00', '\x00', '\x00', '\x00', now(), now()), ('polar_access_token', '\x00', '\x00', '\x00', '\x00', now(), now())`)

	q.execFile(billingContractUp)

	if got := q.scanString(`SELECT provider_product_id FROM billing_subscriptions WHERE id = 'bs1'`); got != "101" {
		t.Errorf("subscription product = %q, want 101", got)
	}
	if got := q.scanString(`SELECT provider_product_id FROM billing_payments WHERE id = 'bp1'`); got != "101" {
		t.Errorf("payment product = %q, want 101", got)
	}
	if n := q.scanInt(`SELECT count(*) FROM information_schema.columns WHERE column_name = 'provider_variant_id'`); n != 0 {
		t.Errorf("%d provider_variant_id columns left", n)
	}
	if n := q.scanInt(`SELECT count(*) FROM pg_class WHERE relname = 'billing_variant_mappings'`); n != 0 {
		t.Error("billing_variant_mappings left")
	}
	if got := q.scanString(`SELECT string_agg(name, ',' ORDER BY name) FROM secret`); got != "polar_access_token" {
		t.Errorf("secrets = %q, want only polar_access_token", got)
	}
	q.exec(`INSERT INTO billing_webhook_events (id, provider, event_name, body_sha256, provider_event_id, payload) VALUES
		('we1', 'polar', 'order.paid', 'same', 'evt_1', '{}'), ('we2', 'polar', 'order.paid', 'same', 'evt_2', '{}')`)
}
