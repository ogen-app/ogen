package textdiff

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestLines(t *testing.T) {
	none := []string{}
	tests := []struct {
		name          string
		before, after string
		want          []Change
	}{
		{"same", "a\nb", "a\nb", nil},
		{"one line rewritten", "Hook\nOld claim.\nCTA", "Hook\nNew claim.\nCTA", []Change{{Before: []string{"Old claim."}, After: []string{"New claim."}}}},
		{"a run rewritten as one", "a\nb\nc\nd", "a\nB\nC\nd", []Change{{Before: []string{"b", "c"}, After: []string{"B", "C"}}}},
		{"added", "a\nc", "a\nb\nc", []Change{{Before: none, After: []string{"b"}}}},
		{"removed", "a\nb\nc", "a\nc", []Change{{Before: []string{"b"}, After: none}}},
		{"two apart", "a\nb\nc\nd\ne", "a\nB\nc\nd\nE", []Change{{Before: []string{"b"}, After: []string{"B"}}, {Before: []string{"e"}, After: []string{"E"}}}},
		{"from nothing", "", "a", []Change{{Before: none, After: []string{"a"}}}},
		// A blank line added and one removed read apart.
		{"blank line added", "a", "a\n", []Change{{Before: none, After: []string{""}}}},
		{"blank line removed", "a\n", "a", []Change{{Before: []string{""}, After: none}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Lines(tt.before, tt.after)
			if !slices.EqualFunc(got, tt.want, func(x, y Change) bool {
				return slices.Equal(x.Before, y.Before) && slices.Equal(x.After, y.After) && (x.Before == nil) == (y.Before == nil) && (x.After == nil) == (y.After == nil)
			}) {
				t.Fatalf("Lines = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// At is where each run's new lines start in the new text.
func TestLines_At(t *testing.T) {
	tests := []struct {
		name          string
		before, after string
		want          []int
	}{
		{"added at the start", "b\nc", "a\nb\nc", []int{0}},
		{"added at the end", "a\nb", "a\nb\nc\nd", []int{2}},
		{"rewritten in the middle", "a\nb\nc", "a\nB\nc", []int{1}},
		{"removed in the middle", "a\nb\nc", "a\nc", []int{1}},
		{"removed at the end", "a\nb\nc", "a", []int{1}},
		{"two runs after an added paragraph", "a\n\nb\n\nc", "a\n\nnew\n\nb\n\nC", []int{2, 6}},
		{"from nothing", "", "a\nb", []int{0}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Lines(tt.before, tt.after)
			at := make([]int, len(got))
			for i, c := range got {
				at[i] = c.At
			}
			if !slices.Equal(at, tt.want) {
				t.Fatalf("At = %v, want %v (changes %#v)", at, tt.want, got)
			}
		})
	}
}

// A text too long to compare by lines is one change of the whole, placed
// nowhere.
func TestLines_TooLong(t *testing.T) {
	long := strings.Repeat("line\n", MaxLines+1)
	if got := Lines(long, long+"more"); len(got) != 1 || len(got[0].Before) != MaxLines+2 || got[0].At != -1 {
		t.Fatalf("Lines = %d changes", len(got))
	}
}

// At stays out of JSON: a writer given changes reads what it read before.
func TestChange_JSON(t *testing.T) {
	b, err := json.Marshal(Lines("a\nb", "a\nB"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `[{"before":["b"],"after":["B"]}]`; string(b) != want {
		t.Fatalf("JSON = %s, want %s", b, want)
	}
}

func TestTargeted(t *testing.T) {
	post := "Hook\n\nOne.\n\nTwo.\n\nThree.\n\nFour.\n\nCTA"
	tests := []struct {
		name          string
		before, after string
		want          int
	}{
		{"same", post, post, 0},
		{"one line of many", post, strings.Replace(post, "Two.", "Second.", 1), 1},
		{"a short post rewritten", "Old claim.", "New claim.", 1},
		{"most lines rewritten", post, "Hook\n\n1.\n\n2.\n\n3.\n\n4.\n\nCTA", 0},
		{"too many lines added", "a", "a\n" + strings.Repeat("new\n", MaxShown+1), 0},
		{"a few lines added", "a\nb\nc", "a\nb\nc\nd\ne", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Targeted(tt.before, tt.after); len(got) != tt.want {
				t.Fatalf("Targeted = %#v, want %d changes", got, tt.want)
			}
		})
	}
}
