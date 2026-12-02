package storage

import (
	"encoding/json"
	"flag"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/kernel/config"
)

var updateVectors = flag.Bool("update-vectors", false, "rewrite the assets Worker's signed URL test vectors")

// vectorsPath is shared with the assets Worker's tests, which check that the
// Worker accepts exactly the URLs this signer mints.
const vectorsPath = "../../../workers/assets/testdata/vectors.json"

type signedURLVector struct {
	Name  string `json:"name"`
	Now   int64  `json:"now"`
	URL   string `json:"url"`
	Key   string `json:"key"`
	Exp   int64  `json:"exp"`
	CT    string `json:"ct,omitempty"`
	Max   int64  `json:"max,omitzero"`
	Valid bool   `json:"valid"`
}

type signedURLVectors struct {
	Secret  string            `json:"secret"`
	Vectors []signedURLVector `json:"vectors"`
}

const vectorSecret = "test-signing-key-0123456789abcdef-0123"

func newTestSigner(now time.Time) *SignedURLs {
	return &SignedURLs{
		base:     "https://assets.example.com",
		key:      []byte(vectorSecret),
		maxBytes: 100_000_000,
		now:      func() time.Time { return now },
	}
}

func buildVectors(t *testing.T) signedURLVectors {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	s := newTestSigner(now)
	ctx := t.Context()
	const videoKey = "t/tenant-1/posts/post-1/videos/tok en+1.mp4"

	put, err := s.PutURL(ctx, videoKey, "video/mp4", 52_428_800, 30*time.Minute)
	if err != nil {
		t.Fatalf("PutURL: %v", err)
	}
	get, err := s.GetURL(ctx, "t/tenant-1/media-previews/abc-1920", 10*time.Minute, 15*time.Minute)
	if err != nil {
		t.Fatalf("GetURL: %v", err)
	}
	return signedURLVectors{Secret: vectorSecret, Vectors: []signedURLVector{
		{Name: "put", Now: now.Unix(), URL: put, Key: videoKey, Exp: now.Add(30 * time.Minute).Unix(), CT: "video/mp4", Max: 52_428_800, Valid: true},
		{Name: "get", Now: now.Unix(), URL: get, Key: "t/tenant-1/media-previews/abc-1920", Exp: now.Truncate(10 * time.Minute).Add(25 * time.Minute).Unix(), Valid: true},
		{Name: "put expired", Now: now.Add(31 * time.Minute).Unix(), URL: put, Key: videoKey, Valid: false},
		{Name: "put tampered max", Now: now.Unix(), URL: strings.Replace(put, "max=52428800", "max=99999999", 1), Key: videoKey, Valid: false},
		{Name: "get tampered key", Now: now.Unix(), URL: strings.Replace(get, "abc-1920", "abd-1920", 1), Valid: false},
	}}
}

// TestSignedURLVectors keeps workers/assets/testdata/vectors.json in step with
// the signer; run with -update-vectors after changing the URL format.
func TestSignedURLVectors(t *testing.T) {
	want := buildVectors(t)
	if *updateVectors {
		b, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(vectorsPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read vectors (run with -update-vectors to create): %v", err)
	}
	var got signedURLVectors
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	wantJSON, _ := json.Marshal(want)
	gotJSON, _ := json.Marshal(got)
	if string(wantJSON) != string(gotJSON) {
		t.Errorf("vectors are stale; run go test ./src/infra/storage -run TestSignedURLVectors -update-vectors\nwant %s\ngot  %s", wantJSON, gotJSON)
	}
}

func TestSignedPutURLClaims(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	s := newTestSigner(now)
	raw, err := s.PutURL(t.Context(), "t/x/posts/p/videos/a.webm", "video/webm", 500_000_000, time.Hour)
	if err != nil {
		t.Fatalf("PutURL: %v", err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "assets.example.com" || u.Path != "/t/x/posts/p/videos/a.webm" {
		t.Errorf("url = %s, want it on the assets host at the key", raw)
	}
	q := u.Query()
	if q.Get("m") != http.MethodPut || q.Get("ct") != "video/webm" {
		t.Errorf("m=%q ct=%q", q.Get("m"), q.Get("ct"))
	}
	// The Worker cannot take more than its own limit, whatever the caller asks.
	if q.Get("max") != "100000000" {
		t.Errorf("max = %s, want the Worker's 100000000", q.Get("max"))
	}
	if want := SignAssetURL([]byte(vectorSecret), "PUT", "t/x/posts/p/videos/a.webm", q.Get("exp"), "video/webm", "100000000"); q.Get("sig") != want {
		t.Errorf("sig = %s, want %s", q.Get("sig"), want)
	}
}

func TestSignedPutURLNeedsTypeAndLimit(t *testing.T) {
	s := newTestSigner(time.Now())
	if _, err := s.PutURL(t.Context(), "k", "", 10, time.Minute); err == nil {
		t.Error("PutURL without a content type = nil error")
	}
	if _, err := s.PutURL(t.Context(), "k", "video/mp4", 0, time.Minute); err == nil {
		t.Error("PutURL without a size limit = nil error")
	}
}

func TestSignedGetURLIsStableWithinWindow(t *testing.T) {
	start := time.Unix(1_800_000_000, 0).Truncate(10 * time.Minute)
	first, _ := newTestSigner(start.Add(time.Minute)).GetURL(t.Context(), "k", 10*time.Minute, 15*time.Minute)
	second, _ := newTestSigner(start.Add(9*time.Minute)).GetURL(t.Context(), "k", 10*time.Minute, 15*time.Minute)
	next, _ := newTestSigner(start.Add(11*time.Minute)).GetURL(t.Context(), "k", 10*time.Minute, 15*time.Minute)
	if first != second {
		t.Errorf("two reads in one window differ:\n%s\n%s", first, second)
	}
	if first == next {
		t.Error("reads in different windows got the same URL")
	}
}

func TestNewClientURLs(t *testing.T) {
	store := newTestStorage(t)
	if NewClientURLs(&config.Config{}, nil) != nil {
		t.Error("no storage: want nil")
	}
	if _, ok := NewClientURLs(&config.Config{}, store).(presignedURLs); !ok {
		t.Error("no assets base: want the storage's presigns")
	}
	cfg := &config.Config{AssetsSignedURLBase: "https://assets.example.com/", AssetsSigningKey: vectorSecret, AssetsMaxPutBytes: 7}
	signed, ok := NewClientURLs(cfg, store).(*SignedURLs)
	if !ok {
		t.Fatal("assets base set: want SignedURLs")
	}
	if signed.base != "https://assets.example.com" || signed.MaxPutBytes() != 7 {
		t.Errorf("base=%q max=%d", signed.base, signed.MaxPutBytes())
	}
}
