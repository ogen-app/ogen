package zernio

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"
)

func TestTelegramConnectDirect(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var body map[string]any
	stub.handle("POST", "/connect/telegram", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		jsonResponse(http.StatusOK, map[string]any{
			"message": "Telegram channel connected successfully",
			"account": map[string]any{"_id": "acc-1", "platform": "telegram", "username": "ogen_updates", "displayName": "Ogen Updates", "isActive": true, "chatType": "channel"},
		})(w, r)
	})

	c := NewClient(StaticKey("test-key"), stub.URL, ClientOpts{Timeout: time.Second})
	got, err := c.TelegramConnectDirect(t.Context(), "p1", "@ogen_updates")
	if err != nil {
		t.Fatal(err)
	}
	if body["chatId"] != "@ogen_updates" || body["profileId"] != "p1" {
		t.Fatalf("body = %v", body)
	}
	if _, ok := body["purpose"]; ok {
		t.Fatal("purpose must never be sent: it makes an account that can't publish")
	}
	if got.AccountID != "acc-1" || got.ChatType != "channel" || got.ChatID != "@ogen_updates" {
		t.Fatalf("chat = %+v", got)
	}
}

func TestTelegramConnectDirectBotNotAdmin(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	stub.handle("POST", "/connect/telegram", jsonResponse(http.StatusBadRequest, map[string]string{"error": "Bot is not an admin"}))
	c := NewClient(StaticKey("test-key"), stub.URL, ClientOpts{Timeout: time.Second})
	if _, err := c.TelegramConnectDirect(t.Context(), "p1", "@x_channel"); !IsStatus(err, http.StatusBadRequest) {
		t.Fatalf("err = %v, want a 400", err)
	}
}

func TestTelegramConnectCodeAndStatus(t *testing.T) {
	stub := newStubServer()
	defer stub.Close()
	var sawProfile, sawCode string
	stub.handle("GET", "/connect/telegram", func(w http.ResponseWriter, r *http.Request) {
		sawProfile = r.URL.Query().Get("profileId")
		jsonResponse(http.StatusOK, map[string]any{
			"code": "ZRN-ABC123", "expiresAt": "2027-01-01T12:15:00.000Z", "expiresIn": 900, "botUsername": "LateScheduleBot",
		})(w, r)
	})
	stub.handle("PATCH", "/connect/telegram", func(w http.ResponseWriter, r *http.Request) {
		sawCode = r.URL.Query().Get("code")
		jsonResponse(http.StatusOK, map[string]any{
			"status": "connected", "chatId": "-1001234567890", "chatTitle": "My Channel", "chatType": "supergroup",
			"account": map[string]any{"_id": "acc-9", "platform": "telegram", "username": "mychannel", "displayName": "My Channel"},
		})(w, r)
	})

	c := NewClient(StaticKey("test-key"), stub.URL, ClientOpts{Timeout: time.Second})
	code, err := c.TelegramConnectCode(t.Context(), "p1")
	if err != nil {
		t.Fatal(err)
	}
	if sawProfile != "p1" || code.Code != "ZRN-ABC123" || code.BotUsername != "LateScheduleBot" || code.ExpiresAt.IsZero() {
		t.Fatalf("code = %+v, profile = %q", code, sawProfile)
	}
	st, err := c.TelegramConnectStatus(t.Context(), "ZRN-ABC123")
	if err != nil {
		t.Fatal(err)
	}
	if sawCode != "ZRN-ABC123" || st.Status != TelegramCodeConnected || st.Chat == nil {
		t.Fatalf("status = %+v", st)
	}
	if st.Chat.AccountID != "acc-9" || st.Chat.ChatID != "-1001234567890" || st.Chat.ChatType != "supergroup" {
		t.Fatalf("chat = %+v", st.Chat)
	}
}
