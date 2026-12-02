package loginsecurity

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

const firefoxOnWindows = "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:131.0) Gecko/20100101 Firefox/131.0"

// A browser that lost its cookie and signs in again from the owner's network is
// enrolled without an email: the case behind repeated alerts to owners who use
// private windows or several browser profiles.
func TestObserveSameBrowserOnSameNetworkIsSilent(t *testing.T) {
	f := newFixture(t)
	f.loginFrom(t, "")
	f.now = f.now.Add(time.Hour)
	f.loginFrom(t, "")

	if f.devices(t) != 2 || f.emails.count() != 0 {
		t.Fatalf("cookieless login on a familiar network: %d devices, %d emails; want 2 and 0", f.devices(t), f.emails.count())
	}
	if n := f.count(t, (*models.LoginAlertToken)(nil), "account_id = ?", f.login.AccountID); n != 0 {
		t.Fatalf("%d alert tokens stored, want 0", n)
	}
}

// IPv6 hosts rotate the lower 64 bits for privacy, so the /64 is the network.
func TestObserveSameIPv6PrefixIsSilent(t *testing.T) {
	f := newFixture(t)
	f.loginAt(t, "2a00:1358:e2f2:d300:8da1:d389:e2c2:5fb0")
	f.loginAt(t, "2a00:1358:e2f2:d300:88fd:997d:d550:436e")
	if f.emails.count() != 0 {
		t.Fatalf("same /64 sent %d alerts, want 0", f.emails.count())
	}
	f.loginAt(t, "2a00:1358:e2f2:d301::1")
	if f.emails.count() != 1 {
		t.Fatalf("another /64 sent %d alerts, want 1", f.emails.count())
	}
}

func TestObserveFamiliarNetworkNeedsTheSameBrowserKind(t *testing.T) {
	f := newFixture(t)
	f.loginFrom(t, "")
	f.login.UserAgent = firefoxOnWindows
	f.loginFrom(t, "")
	if f.emails.count() != 1 {
		t.Fatalf("another browser on the same network sent %d alerts, want 1", f.emails.count())
	}
}

func TestObserveFamiliarNetworkExpires(t *testing.T) {
	f := newFixture(t)
	f.loginFrom(t, "")
	f.now = f.now.Add(familiarWindow + time.Minute)
	f.loginFrom(t, "")
	if f.emails.count() != 1 {
		t.Fatalf("a match older than the window sent %d alerts, want 1", f.emails.count())
	}
}

func TestSameNetwork(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"203.0.113.42", "203.0.113.42", true},
		{"203.0.113.42", "203.0.113.43", false},
		{"203.0.113.42", "::ffff:203.0.113.42", true},
		{"2a00:1358:e2f2:d300::1", "2a00:1358:e2f2:d300:ffff::2", true},
		{"2a00:1358:e2f2:d300::1", "2a00:1358:e2f2:d301::1", false},
		{"fe80::1%en0", "fe80::2", true},
		{"203.0.113.42", "2a00:1358:e2f2:d300::1", false},
		{"", "", false},
		{"not-an-ip", "not-an-ip", false},
	} {
		if got := sameNetwork(c.a, c.b); got != c.want {
			t.Errorf("sameNetwork(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
