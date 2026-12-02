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
