package storage

import (
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/kernel/config"
)

// TestDeletePrefixRejectsNonFolder: a prefix that is empty or not a folder
// would match far more than one asset's or post's objects, so it is refused
// before any request is made.
func TestDeletePrefixRejectsNonFolder(t *testing.T) {
	s := newTestStorage(t)
	for _, prefix := range []string{"", "/", "//", "assets", "t/x/assets/a1"} {
		if err := s.DeletePrefix(t.Context(), prefix); err == nil {
			t.Errorf("DeletePrefix(%q) = nil, want a refusal", prefix)
		}
	}
}

func newTestStorage(t *testing.T) Storage {
	t.Helper()
	s, err := New(&config.Config{StorageEndpoint: "http://127.0.0.1:1", StorageRegion: "auto", StorageBucket: "b", StorageAccessKey: "k", StorageSecretKey: "s"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// TestCacheableGetURLIsStableWithinWindow: reads within one window get the same
// URL, valid for window+ttl and telling the browser to cache it that long.
func TestCacheableGetURLIsStableWithinWindow(t *testing.T) {
	s := newTestStorage(t)
	// A window far longer than the test, so both reads fall in the same one.
	const window, ttl = 24 * time.Hour, 15 * time.Minute
	first, err := s.CacheableGetURL(t.Context(), "t/x/a.jpg", window, ttl)
	if err != nil {
		t.Fatalf("CacheableGetURL: %v", err)
	}
	second, err := s.CacheableGetURL(t.Context(), "t/x/a.jpg", window, ttl)
	if err != nil {
		t.Fatalf("CacheableGetURL: %v", err)
	}
	if first != second {
		t.Errorf("two reads in one window differ:\n%s\n%s", first, second)
	}
	u, err := url.Parse(first)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	q := u.Query()
	lifetime := strconv.Itoa(int((window + ttl).Seconds()))
	if got := q.Get("X-Amz-Expires"); got != lifetime {
		t.Errorf("X-Amz-Expires = %s, want %s", got, lifetime)
	}
	if got, want := q.Get("response-cache-control"), "private, max-age="+lifetime; got != want {
		t.Errorf("response-cache-control = %q, want %q", got, want)
	}
	if got, want := q.Get("X-Amz-Date"), time.Now().Truncate(window).UTC().Format("20060102T150405Z"); got != want {
		t.Errorf("X-Amz-Date = %s, want the window start %s", got, want)
	}
}

// TestCacheableGetURLChangesAcrossWindows: the next window signs a new URL.
func TestCacheableGetURLChangesAcrossWindows(t *testing.T) {
	s := newTestStorage(t)
	a, err := s.CacheableGetURL(t.Context(), "t/x/a.jpg", time.Second, time.Minute)
	if err != nil {
		t.Fatalf("CacheableGetURL: %v", err)
	}
	time.Sleep(1100 * time.Millisecond)
	b, err := s.CacheableGetURL(t.Context(), "t/x/a.jpg", time.Second, time.Minute)
	if err != nil {
		t.Fatalf("CacheableGetURL: %v", err)
	}
	if a == b {
		t.Error("reads in different windows got the same URL")
	}
}
