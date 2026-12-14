package language

import "testing"

func TestCatalog(t *testing.T) {
	if got := len(All()); got != 32 {
		t.Fatalf("All() = %d languages, want 32", got)
	}
	for _, l := range All() {
		for _, in := range []string{l.Code, l.Name, l.NativeName} {
			if got, ok := Normalize(in); !ok || got != l.Code {
				t.Errorf("Normalize(%q) = %q, %v; want %q", in, got, ok, l.Code)
			}
		}
	}
}

func TestNormalize(t *testing.T) {
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{"  ", "", true},
		{"DE", "de", true},
		{"de-DE", "de", true},
		{"pt_BR", "pt", true},
		{"german", "de", true},
		{"espanol", "es", true},
		{"cestina", "cs", true},
		{" Українська ", "uk", true},
		{"Englisch", "", false},
		{"xx-YY", "", false},
		{"klingon", "", false},
	}
	for _, tt := range tests {
		got, ok := Normalize(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("Normalize(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
}

func TestPromptName(t *testing.T) {
	for in, want := range map[string]string{"de": "German (de)", "": "English (en)", "xx": "English (en)"} {
		if got := PromptName(in); got != want {
			t.Errorf("PromptName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAllSortedByName(t *testing.T) {
	all := All()
	for i := 1; i < len(all); i++ {
		if all[i-1].Name > all[i].Name {
			t.Fatalf("not sorted: %s before %s", all[i-1].Name, all[i].Name)
		}
	}
}
