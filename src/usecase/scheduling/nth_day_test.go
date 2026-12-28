package scheduling

import (
	"testing"
	"time"
)

func TestNthPublishingDayAfter(t *testing.T) {
	weekdays := EnabledWeekdays([]string{"mon", "tue", "wed", "thu", "fri"})
	// Thursday 10 December 2026, late in the day.
	thu := time.Date(2026, 12, 10, 23, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		k       int
		enabled map[time.Weekday]bool
		want    string
	}{
		{1, weekdays, "2026-12-11"}, // Fri
		{2, weekdays, "2026-12-14"}, // Mon: the weekend skipped
		{6, weekdays, "2026-12-18"}, // wraps the week
		{8, weekdays, "2026-12-22"}, // k > 7
		{1, nil, "2026-12-11"},      // no days given: every day
		{3, EnabledWeekdays([]string{"thu"}), "2026-12-31"},
	} {
		if got := NthPublishingDayAfter(thu, tc.k, tc.enabled).Format(time.DateOnly); got != tc.want {
			t.Errorf("k=%d: %s, want %s", tc.k, got, tc.want)
		}
	}
}
