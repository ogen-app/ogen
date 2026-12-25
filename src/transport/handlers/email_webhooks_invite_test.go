package handlers

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

type bounceLogs struct {
	repository.EmailLogRepository
	byMessage map[string]*models.EmailLog
}

func (l bounceLogs) GetByProviderMessageID(_ context.Context, id string) (*models.EmailLog, error) {
	return l.byMessage[id], nil
}

type noSuppressions struct {
	repository.EmailSuppressionRepository
}

func (noSuppressions) Upsert(context.Context, *models.EmailSuppression) error { return nil }

type noEvents struct {
	repository.EmailEventRepository
}

func (noEvents) Record(context.Context, *models.EmailEvent) error { return nil }

type recordedBounces struct{ got []string }

func (b *recordedBounces) EmailBounced(ctx context.Context, tenantID, inviteID string, send int) error {
	if tid, _ := tenantctx.From(ctx); tid != tenantID {
		b.got = append(b.got, "wrong tenant in ctx")
	}
	b.got = append(b.got, tenantID+"/"+inviteID+"/"+strconv.Itoa(send))
	return nil
}

func TestResendWebhook_ConnectInviteBounce(t *testing.T) {
	secret, _ := svixSecretAndSig(receiptsSecretKey, "x", "0", nil)
	logs := bounceLogs{byMessage: map[string]*models.EmailLog{
		"em-invite":  {ID: "l1", TenantID: "t1", IdempotencyKey: "connect_invite:ci1:2"},
		"em-result":  {ID: "l2", TenantID: "t1", IdempotencyKey: "connect_invite_connected:ci1"},
		"em-welcome": {ID: "l3", TenantID: "t1", IdempotencyKey: "welcome:u1"},
	}}
	h := NewResendWebhookHandler(noSuppressions{}, logs, noEvents{}, func(context.Context) (string, error) { return secret, nil })
	bounces := &recordedBounces{}
	h.SetConnectInviteBounces(bounces)
	app := fiber.New()
	h.Register(app)

	old := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	for i, id := range []string{"em-invite", "em-result", "em-welcome"} {
		body := []byte(`{"type":"email.bounced","data":{"email_id":"` + id + `","to":["anna@example.com"]}}`)
		if code := postResend(t, app, "msg_b"+strconv.Itoa(i), body); code != fiber.StatusOK {
			t.Fatalf("%s: status %d", id, code)
		}
	}
	if len(bounces.got) != 1 || bounces.got[0] != "t1/ci1/2" {
		t.Fatalf("bounced links = %v, want [t1/ci1/2]", bounces.got)
	}

	// A recent bounce whose send isn't logged yet is asked for again; an old
	// one is acknowledged.
	recent := []byte(`{"type":"email.bounced","data":{"email_id":"em-early","to":["anna@example.com"]}}`)
	if code := postResend(t, app, "msg_early", recent); code != fiber.StatusInternalServerError {
		t.Fatalf("recent unknown bounce: status %d, want 500 so Resend retries", code)
	}
	stale := []byte(`{"type":"email.bounced","created_at":"` + old + `","data":{"email_id":"em-gone","to":["anna@example.com"]}}`)
	if code := postResend(t, app, "msg_stale", stale); code != fiber.StatusOK {
		t.Fatalf("old unknown bounce: status %d, want 200", code)
	}
}
