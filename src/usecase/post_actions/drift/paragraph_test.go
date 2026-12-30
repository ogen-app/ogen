package drift

import (
	"strings"
	"testing"
)

func TestParagraphAt(t *testing.T) {
	text := strings.Split("Hook\n\nOne a.\nOne b.\n\n\nTwo.\n  \nThree.\n", "\n")
	tests := []struct {
		name string
		at   int
		want int // 0 for nil
	}{
		{"the first line", 0, 1},
		{"a paragraph's first line", 2, 2},
		{"a paragraph's second line", 3, 2},
		{"a blank line counts from the next paragraph", 1, 2},
		{"two blank lines", 4, 3},
		{"a whitespace-only line is blank", 7, 4},
		{"the last paragraph", 8, 4},
		{"a trailing blank line has none after it", 9, 0},
		{"past the end", 10, 0},
		{"the whole text past MaxLines", -1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := paragraphAt(text, tt.at)
			switch {
			case tt.want == 0 && got != nil:
				t.Fatalf("paragraphAt(%d) = %d, want nil", tt.at, *got)
			case tt.want != 0 && (got == nil || *got != tt.want):
				t.Fatalf("paragraphAt(%d) = %v, want %d", tt.at, got, tt.want)
			}
		})
	}
}
