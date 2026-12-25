package templates

import (
	"strings"
	"testing"
)

// TestRenderConnectInvite checks the connect_invite template branches between
// a new connect and a reconnect, and leaves out the note and greeting when the
// sender gave none.
func TestRenderConnectInvite(t *testing.T) {
	tmpl := defaultByKey(t, KeyConnectInvite)

	t.Run("connect", func(t *testing.T) {
		r, err := Render(tmpl, Data{
			Name:          "Anna",
			WorkspaceName: "Lumen Studio",
			InviterName:   "Dana Reyes",
			Platform:      "LinkedIn",
			Message:       "Please connect the Bloom Coffee page.",
			InviteURL:     "https://app.example/connect/tok123",
			ExpiresAt:     "1 January 2027",
		})
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if r.Subject != "Dana Reyes asks you to connect LinkedIn to Lumen Studio" {
			t.Errorf("subject: %q", r.Subject)
		}
		for _, body := range []string{r.HTML, r.Text} {
			for _, want := range []string{"Hi Anna", "Lumen Studio", "Bloom Coffee page", "connect/tok123", "1 January 2027", "Connect"} {
				if !strings.Contains(body, want) {
					t.Errorf("connect body missing %q in %q", want, body)
				}
			}
			if strings.Contains(body, "Reconnect") {
				t.Errorf("connect body uses reconnect copy: %q", body)
			}
		}
	})

	t.Run("reconnect without note or name", func(t *testing.T) {
		r, err := Render(tmpl, Data{
			WorkspaceName: "Lumen Studio",
			InviterName:   "Dana Reyes",
			Platform:      "LinkedIn",
			AccountName:   "Bloom Coffee",
			InviteURL:     "https://app.example/connect/tok456",
			ExpiresAt:     "1 January 2027",
		})
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if r.Subject != "Dana Reyes asks you to reconnect Bloom Coffee on LinkedIn" {
			t.Errorf("subject: %q", r.Subject)
		}
		for _, body := range []string{r.HTML, r.Text} {
			if !strings.Contains(body, "Reconnect Bloom Coffee on LinkedIn") {
				t.Errorf("reconnect body: %q", body)
			}
			if strings.Contains(body, "Hi ") {
				t.Errorf("greeting without a name: %q", body)
			}
		}
		if strings.Contains(r.HTML, "background-color:#f9f8f7") {
			t.Errorf("note block rendered without a note")
		}
	})
}
