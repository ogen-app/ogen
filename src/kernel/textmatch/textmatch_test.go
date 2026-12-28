package textmatch

import (
	"slices"
	"testing"
)

func TestTokenize(t *testing.T) {
	got := Tokenize("The 3 Pricing Myths, and why stories matter — for CFOs!")
	want := []string{"3", "cfo", "matter", "myth", "pricing", "story"}
	if !slices.Equal(got, want) {
		t.Fatalf("tokens = %v, want %v", got, want)
	}
	for in, want := range map[string]string{"bus": "bus", "class": "class", "analysis": "analysis", "ties": "tie", "posts": "post", "companies": "company"} {
		if got := singular(in); got != want {
			t.Errorf("singular(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJaccard(t *testing.T) {
	for _, tc := range []struct {
		a, b []string
		want float64
	}{
		{nil, nil, 0},
		{[]string{"a", "b"}, []string{"a", "b"}, 1},
		{[]string{"a", "b", "c"}, []string{"b", "c", "d"}, 0.5},
		{[]string{"a"}, []string{"b"}, 0},
	} {
		if got := Jaccard(tc.a, tc.b); got != tc.want {
			t.Errorf("Jaccard(%v, %v) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
