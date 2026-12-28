package post_assistant

import (
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/kernel/textdiff"
)

// The carry-over instruction lists only the changed lines, and the limits.
func TestCarryInstruction(t *testing.T) {
	changes := []textdiff.Change{{Before: []string{"old price"}, After: []string{"new price"}}, {After: []string{"a new line"}}}
	single := carryInstruction(changes, "LinkedIn", false, 3000)
	for _, want := range []string{"> old price", "> new price", "> a new line", "LinkedIn", "within 3000 characters", "keep every other line"} {
		if !strings.Contains(single, want) {
			t.Errorf("instruction lacks %q:\n%s", want, single)
		}
	}
	if strings.Count(single, "Change ") != 2 {
		t.Errorf("instruction lists %d changes, want 2", strings.Count(single, "Change "))
	}
	if thread := carryInstruction(changes, "X", true, 280); !strings.Contains(thread, "thread") || !strings.Contains(thread, "at most 280 characters") {
		t.Errorf("thread instruction:\n%s", thread)
	}
}
