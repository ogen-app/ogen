package analytics

import (
	"testing"
	"time"
)

func TestClampPinterestRange(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

	cases := []struct {
		name             string
		from, to         time.Time
		wantFrom, wantTo time.Time
	}{
		{"defaults to the last 30 days", time.Time{}, time.Time{}, today.AddDate(0, 0, -30), today},
		{"keeps a range inside the window", day(11, 1), day(11, 30), day(11, 1), day(11, 30)},
		{"moves an old from up to 89 days ago", day(1, 1), day(11, 30), today.AddDate(0, 0, -89), day(11, 30)},
		{"pulls a future to back to today", day(12, 1), day(12, 31), day(12, 1), today},
		{"never ends before it starts", day(12, 20), day(12, 31), today, today},
	}
	for _, tc := range cases {
		from, to, ok := ClampPinterestRange(tc.from, tc.to, now)
		if !ok || !from.Equal(tc.wantFrom) || !to.Equal(tc.wantTo) {
			t.Errorf("%s: got %s..%s (ok %v), want %s..%s", tc.name, from.Format(time.DateOnly), to.Format(time.DateOnly), ok,
				tc.wantFrom.Format(time.DateOnly), tc.wantTo.Format(time.DateOnly))
		}
	}

	// A range that ends before the kept days can't be served at all.
	if _, _, ok := ClampPinterestRange(time.Time{}, day(1, 1), now); ok {
		t.Error("a range ending in January was accepted")
	}
}
