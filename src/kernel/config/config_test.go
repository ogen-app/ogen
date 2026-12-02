package config

import "testing"

func TestLoad_PublicReadNeedsPublicURL(t *testing.T) {
	cases := []struct {
		name       string
		endpoint   string
		publicRead string
		publicURL  string
		wantErr    bool
	}{
		{"public read without a public URL", "https://r2.example.com", "true", "", true},
		{"public read with a public URL", "https://r2.example.com", "true", "https://assets.example.com", false},
		{"signed reads need no public URL", "https://r2.example.com", "false", "", false},
		{"storage disabled", "", "true", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STORAGE_ENDPOINT", tc.endpoint)
			t.Setenv("STORAGE_PUBLIC_READ", tc.publicRead)
			t.Setenv("STORAGE_PUBLIC_URL", tc.publicURL)
			_, err := Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Load() error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestLoad_AssetsSigningConfiguredTogether(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	cases := []struct {
		name    string
		base    string
		key     string
		wantErr bool
	}{
		{"neither", "", "", false},
		{"both", "https://assets.example.com", key, false},
		{"trailing slash", "https://assets.example.com/", key, false},
		{"key without base", "", key, true},
		{"base without key", "https://assets.example.com", "", true},
		{"short key", "https://assets.example.com", "short", true},
		{"base with a path", "https://assets.example.com/files", key, true},
		{"base without a scheme", "assets.example.com", key, true},
		{"base with a fragment", "https://assets.example.com/#prod", key, true},
		{"base with user information", "https://user@assets.example.com", key, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ASSETS_SIGNED_URL_BASE", tc.base)
			t.Setenv("ASSETS_SIGNING_KEY", tc.key)
			_, err := Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Load() error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}
