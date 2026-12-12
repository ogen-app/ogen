package seriesplan

import (
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
)

func day(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }

func TestDays(t *testing.T) {
	// Thursday 2026-10-01 to Wednesday 2026-10-28: four whole weeks.
	start, end := new(day(time.October, 1)), new(day(time.October, 28))
	cases := []struct {
		name string
		r    *models.SeriesRhythm
		want []time.Time
	}{
		{"occasional", nil, nil},
		{"invalid", &models.SeriesRhythm{Times: 0, Per: "week"}, nil},
		{"twice a week", &models.SeriesRhythm{Times: 2, Per: "week"}, []time.Time{
			day(time.October, 1), day(time.October, 4), day(time.October, 8), day(time.October, 11),
			day(time.October, 15), day(time.October, 18), day(time.October, 22), day(time.October, 25),
		}},
		{"every Friday", &models.SeriesRhythm{Times: 1, Per: "week", Weekday: "friday"}, []time.Time{
			day(time.October, 2), day(time.October, 9), day(time.October, 16), day(time.October, 23),
		}},
		{"every 2 weeks on Tuesday", &models.SeriesRhythm{Times: 1, Per: "week", Every: 2, Weekday: "tuesday"}, []time.Time{
			day(time.October, 6), day(time.October, 20),
		}},
		{"every 2 weeks", &models.SeriesRhythm{Times: 1, Per: "week", Every: 2}, []time.Time{
			day(time.October, 1), day(time.October, 15),
		}},
		{"once a month", &models.SeriesRhythm{Times: 1, Per: "month"}, []time.Time{day(time.October, 1)}},
	}
	for _, c := range cases {
		got := Days(c.r, start, end, time.UTC)
		if len(got) != len(c.want) {
			t.Errorf("%s: Days = %v, want %v", c.name, got, c.want)
			continue
		}
		for i := range got {
			if !got[i].Equal(c.want[i]) {
				t.Errorf("%s: Days = %v, want %v", c.name, got, c.want)
				break
			}
		}
		if n := Claim(c.r, start, end, time.UTC); n != len(c.want) {
			t.Errorf("%s: Claim = %d, want %d", c.name, n, len(c.want))
		}
	}
}

// A campaign with no end date, planned Dec 2–29 from a Tuesday Dec 1 start:
// the rhythm's weeks run from the start, the week holding Dec 29 runs whole
// rather than squeezing its two posts onto that one day, and only the days in
// the window are kept.
func TestDaysIn_RollingWindow(t *testing.T) {
	start, from, to := day(time.December, 1), day(time.December, 2), day(time.December, 29)
	twice := DaysIn(&models.SeriesRhythm{Times: 2, Per: "week"}, start, from, to, time.UTC)
	want := []time.Time{
		day(time.December, 4), day(time.December, 8), day(time.December, 11), day(time.December, 15),
		day(time.December, 18), day(time.December, 22), day(time.December, 25), day(time.December, 29),
	}
	if len(twice) != len(want) {
		t.Fatalf("twice a week = %v, want %v", twice, want)
	}
	for i := range want {
		if !twice[i].Equal(want[i]) {
			t.Fatalf("twice a week = %v, want %v", twice, want)
		}
	}

	// Every third Tuesday keeps the weeks it has from the start: Dec 22 only.
	tue := DaysIn(&models.SeriesRhythm{Times: 1, Per: "week", Every: 3, Weekday: "tuesday"},
		start, day(time.December, 8), time.Date(2027, time.January, 4, 0, 0, 0, 0, time.UTC), time.UTC)
	if len(tue) != 1 || !tue[0].Equal(day(time.December, 22)) {
		t.Fatalf("every third Tuesday = %v, want [Dec 22]", tue)
	}

	// A monthly rhythm's month runs whole past the window too: January's
	// posts are Jan 1 and Jan 16, not Jan 1 and Jan 6 squeezed before Jan 10.
	monthly := DaysIn(&models.SeriesRhythm{Times: 2, Per: "month"}, start, day(time.December, 11),
		time.Date(2027, time.January, 10, 0, 0, 0, 0, time.UTC), time.UTC)
	jan1 := time.Date(2027, time.January, 1, 0, 0, 0, 0, time.UTC)
	if len(monthly) != 2 || !monthly[0].Equal(day(time.December, 16)) || !monthly[1].Equal(jan1) {
		t.Fatalf("twice a month = %v, want [Dec 16, Jan 1]", monthly)
	}
}

func TestDays_PartialTrailingWeek(t *testing.T) {
	// Thursday to the next Sunday: one whole week and a Thursday-Sunday tail.
	start, end := new(day(time.October, 1)), new(day(time.October, 11))
	// The tail has a Friday, so it gets one; it has no Tuesday, so it gets none.
	if got := Claim(&models.SeriesRhythm{Times: 1, Per: "week", Weekday: "friday"}, start, end, time.UTC); got != 2 {
		t.Fatalf("Friday claim = %d, want 2", got)
	}
	if got := Claim(&models.SeriesRhythm{Times: 1, Per: "week", Weekday: "tuesday"}, start, end, time.UTC); got != 1 {
		t.Fatalf("Tuesday claim = %d, want 1", got)
	}
	// Without a weekday the claim is times per started period, as the goal counts it.
	if got := Claim(&models.SeriesRhythm{Times: 2, Per: "week"}, start, end, time.UTC); got != 4 {
		t.Fatalf("twice-a-week claim = %d, want 4", got)
	}
}

func TestDays_CampaignTimezone(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skip(err)
	}
	// 2026-10-02 03:00 UTC is still Thursday 1 October in Los Angeles, and
	// 2026-10-08 03:00 UTC still Wednesday 7 October: one week there.
	start := new(time.Date(2026, time.October, 2, 3, 0, 0, 0, time.UTC))
	end := new(time.Date(2026, time.October, 8, 3, 0, 0, 0, time.UTC))
	got := Days(&models.SeriesRhythm{Times: 1, Per: "week", Weekday: "thursday"}, start, end, loc)
	if len(got) != 1 || got[0].Day() != 1 || got[0].Location() != loc {
		t.Fatalf("Days = %v", got)
	}
}
