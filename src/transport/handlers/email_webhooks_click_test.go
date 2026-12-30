package handlers

import (
	"context"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/ogen-app/ogen/src/domain/models"
)

type keptEvents struct {
	noEvents
	got []*models.EmailEvent
}

func (k *keptEvents) Record(_ context.Context, ev *models.EmailEvent) error {
	k.got = append(k.got, ev)
	return nil
}

// TestResendWebhook_ClickKeepsTheLink stores the clicked link with the
// event, which a broadcast's report counts clicks by.
func TestResendWebhook_ClickKeepsTheLink(t *testing.T) {
	secret, _ := svixSecretAndSig(receiptsSecretKey, "x", "0", nil)
	logs := bounceLogs{byMessage: map[string]*models.EmailLog{"em1": {ID: "l1"}}}
	events := &keptEvents{}
	h := NewResendWebhookHandler(noSuppressions{}, logs, events, func(context.Context) (string, error) { return secret, nil })
	app := fiber.New()
	h.Register(app)

	click := []byte(`{"type":"email.clicked","data":{"email_id":"em1","to":["anna@example.com"],"click":{"link":"https://getogen.com/sets?utm_source=email","ipAddress":"1.2.3.4"}}}`)
	open := []byte(`{"type":"email.opened","data":{"email_id":"em1","to":["anna@example.com"]}}`)
	for i, body := range [][]byte{click, open} {
		if code := postResend(t, app, "msg_c"+string(rune('a'+i)), body); code != fiber.StatusOK {
			t.Fatalf("status %d", code)
		}
	}
	if len(events.got) != 2 {
		t.Fatalf("events = %d, want 2", len(events.got))
	}
	if got := events.got[0].Metadata["link"]; got != "https://getogen.com/sets?utm_source=email" {
		t.Errorf("click link = %v", got)
	}
	if events.got[1].Metadata != nil {
		t.Errorf("an open carries metadata %v", events.got[1].Metadata)
	}
}
