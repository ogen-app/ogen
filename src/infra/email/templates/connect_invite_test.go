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

// TestRenderConnectInviteResults checks the emails to a link's creator name
// who used it, the account, and why a sign-in failed.
func TestRenderConnectInviteResults(t *testing.T) {
	r, err := Render(defaultByKey(t, KeyConnectInviteConnected), Data{
		Name: "Dana", WorkspaceName: "Lumen Studio", Platform: "LinkedIn", RecipientName: "Anna",
		AccountName: "Bloom Coffee", DetailsURL: "https://app.example/workspace-settings?link=ci1",
	})
	if err != nil {
		t.Fatalf("render connected: %v", err)
	}
	if r.Subject != "Anna connected Bloom Coffee on LinkedIn" {
		t.Errorf("connected subject: %q", r.Subject)
	}
	for _, body := range []string{r.HTML, r.Text} {
		for _, want := range []string{"Hi Dana", "Anna used your connect link", "Bloom Coffee", "Lumen Studio", "link=ci1"} {
			if !strings.Contains(body, want) {
				t.Errorf("connected body missing %q in %q", want, body)
			}
		}
	}

	r, err = Render(defaultByKey(t, KeyConnectInviteFailed), Data{
		Name: "Dana", Platform: "LinkedIn", AccountName: "Bloom Coffee",
		Reason: "they signed in as a different account than the one to reconnect", ExpiresAt: "1 January 2027",
		DetailsURL: "https://app.example/workspace-settings?link=ci1",
	})
	if err != nil {
		t.Fatalf("render failed: %v", err)
	}
	if r.Subject != "Your LinkedIn connect link didn't work" {
		t.Errorf("failed subject: %q", r.Subject)
	}
	for _, body := range []string{r.HTML, r.Text} {
		for _, want := range []string{"the account's owner tried your connect link", "reconnect", "Bloom Coffee", "different account", "1 January 2027"} {
			if !strings.Contains(body, want) {
				t.Errorf("failed body missing %q in %q", want, body)
			}
		}
	}
}

// TestRenderConnectionExpiringAsksTheOwner checks the second button names
// who connected the account through a link, or asks its owner unnamed, and is
// left out without its link.
func TestRenderConnectionExpiringAsksTheOwner(t *testing.T) {
	tmpl := defaultByKey(t, KeyConnectionExpiring)
	base := Data{Name: "Dana", WorkspaceName: "Lumen", Platform: "LinkedIn", AccountName: "bloom", Stage: StageActionRequired, ReconnectURL: "https://app.example/r"}

	named := base
	named.AskOwnerURL, named.ConnectedByName = "https://app.example/workspace-settings?ask_owner=acc1", "Anna"
	unnamed := base
	unnamed.AskOwnerURL = named.AskOwnerURL
	for _, tc := range []struct {
		data Data
		want string
	}{{named, "Ask Anna to reconnect"}, {unnamed, "Ask the account's owner"}} {
		r, err := Render(tmpl, tc.data)
		if err != nil {
			t.Fatalf("render: %v", err)
		}
		if !strings.Contains(r.HTML, tc.want) || !strings.Contains(r.HTML, "ask_owner=acc1") {
			t.Errorf("html missing %q: %q", tc.want, r.HTML)
		}
		if !strings.Contains(r.Text, "ask_owner=acc1") {
			t.Errorf("text missing the ask-owner link: %q", r.Text)
		}
	}

	r, err := Render(tmpl, base)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(r.HTML, "ask_owner") || strings.Contains(r.Text, "your account,") {
		t.Errorf("ask-owner shown without its link")
	}
}
