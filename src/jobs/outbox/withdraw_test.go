package outbox_test

import (
	"context"
	"testing"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/jobs/outbox"
	"github.com/ogen-app/ogen/src/pgtest"
)

// TestWithdraw deletes a row not yet delivered, so its job never reaches
// river-service, and hands back the job id of one already delivered.
func TestWithdraw(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	w := outbox.NewWriter(db.DB)

	inTx := func(fn func(ctx context.Context, tx bun.Tx) error) {
		t.Helper()
		if err := db.RunInTx(ctx, nil, fn); err != nil {
			t.Fatal(err)
		}
	}
	inTx(func(ctx context.Context, tx bun.Tx) error {
		if err := w.WriteTxAs(ctx, tx.Tx, "run-a", "broadcast_dispatch", emailReq("u1")); err != nil {
			return err
		}
		return w.WriteTxAs(ctx, tx.Tx, "run-b", "broadcast_dispatch", emailReq("u2"))
	})
	if _, err := db.ExecContext(ctx, `UPDATE job_outbox SET sent_at = now(), job_id = 42 WHERE id = 'run-b'`); err != nil {
		t.Fatal(err)
	}

	var undelivered, delivered, gone int64
	inTx(func(ctx context.Context, tx bun.Tx) error {
		var err error
		if undelivered, err = w.Withdraw(ctx, tx.Tx, "run-a"); err != nil {
			return err
		}
		if delivered, err = w.Withdraw(ctx, tx.Tx, "run-b"); err != nil {
			return err
		}
		gone, err = w.Withdraw(ctx, tx.Tx, "run-none")
		return err
	})
	if undelivered != 0 || delivered != 42 || gone != 0 {
		t.Errorf("job ids = %d, %d, %d; want 0, 42, 0", undelivered, delivered, gone)
	}
	if n := pending(t, db); n != 0 {
		t.Errorf("the undelivered row is still pending (%d rows)", n)
	}
}
