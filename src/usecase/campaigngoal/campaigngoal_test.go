package campaigngoal

import (
	"testing"
	"time"
)

func d(y int, m time.Month, day int) *time.Time {
	t := time.Date(y, m, day, 0, 0, 0, 0, time.UTC)
	return &t
}

//go:fix inline

func TestNormalize(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", CadenceMonth, false},
		{"week", CadenceWeek, false},
		{"month", CadenceMonth, false},
		{"day", "", true},
		{"Week", "", true}, // case-sensitive; handler trims but does not lowercase
	}
	for _, c := range cases {
		got, err := Normalize(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("Normalize(%q) expected error, got %q", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("Normalize(%q) unexpected error: %v", c.in, err)
		}
		if got != c.want {
			t.Errorf("Normalize(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPeriods(t *testing.T) {
	cases := []struct {
		name    string
		cadence string
		start   *time.Time
		end     *time.Time
		want    int
	}{
		{"week 2-month span rounds up", CadenceWeek, d(2026, 6, 1), d(2026, 7, 31), 9}, // ceil(61/7)
		{"month 2-month span", CadenceMonth, d(2026, 6, 1), d(2026, 7, 31), 2},
		{"week partial month", CadenceWeek, d(2026, 9, 1), d(2026, 9, 20), 3}, // ceil(20/7)
		{"month single month", CadenceMonth, d(2026, 9, 1), d(2026, 9, 20), 1},
		{"week single day", CadenceWeek, d(2026, 9, 1), d(2026, 9, 1), 1},
		{"month across year boundary", CadenceMonth, d(2025, 12, 15), d(2026, 2, 3), 3},
		{"missing dates → 1", CadenceWeek, nil, nil, 1},
		{"no end date, weekly → the 4-week horizon", CadenceWeek, d(2026, 9, 1), nil, 4},
		{"no end date, monthly → the 1-month horizon", CadenceMonth, d(2026, 9, 1), nil, 1},
		{"end before start → 1", CadenceWeek, d(2026, 9, 10), d(2026, 9, 1), 1},
		{"unknown cadence → 1", "day", d(2026, 6, 1), d(2026, 7, 31), 1},
	}
	for _, c := range cases {
		if got := Periods(c.cadence, c.start, c.end, time.UTC); got != c.want {
			t.Errorf("%s: Periods = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestEffectiveCount(t *testing.T) {
	cases := []struct {
		name      string
		perPeriod *int
		cadence   string
		start     *time.Time
		end       *time.Time
		want      int
	}{
		{"5/week over 9 weeks", new(5), CadenceWeek, d(2026, 6, 1), d(2026, 7, 31), 45},
		{"12/month over 2 months", new(12), CadenceMonth, d(2026, 6, 1), d(2026, 7, 31), 24},
		{"nil count → 0", nil, CadenceMonth, d(2026, 6, 1), d(2026, 7, 31), 0},
		{"zero count → 0", new(0), CadenceMonth, d(2026, 6, 1), d(2026, 7, 31), 0},
		{"missing dates → count×1", new(10), CadenceMonth, nil, nil, 10},
		{"no end date, 5/week → 4 weeks' worth", new(5), CadenceWeek, d(2026, 6, 1), nil, 20},
	}
	for _, c := range cases {
		if got := EffectiveCount(c.perPeriod, c.cadence, c.start, c.end, time.UTC); got != c.want {
			t.Errorf("%s: EffectiveCount = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestWindowsWeekly(t *testing.T) {
	ws := Windows(CadenceWeek, d(2026, 6, 1), d(2026, 6, 20), time.UTC) // 20 days → 3 weeks
	if len(ws) != 3 {
		t.Fatalf("got %d windows, want 3", len(ws))
	}
	// First window starts at the campaign start; windows tile contiguously; the
	// last ends the day after the campaign end.
	if !ws[0].Start.Equal(*d(2026, 6, 1)) {
		t.Errorf("first window start = %v, want 2026-06-01", ws[0].Start)
	}
	if !ws[len(ws)-1].End.Equal(*d(2026, 6, 21)) {
		t.Errorf("last window end = %v, want 2026-06-21 (end+1)", ws[len(ws)-1].End)
	}
	for i := 1; i < len(ws); i++ {
		if !ws[i].Start.Equal(ws[i-1].End) {
			t.Errorf("window %d not contiguous: start %v, prev end %v", i, ws[i].Start, ws[i-1].End)
		}
	}
	if ws[0].Label != "Week 1" || ws[2].Label != "Week 3" {
		t.Errorf("labels = %q..%q, want Week 1..Week 3", ws[0].Label, ws[2].Label)
	}
}

func TestWindowsMonthly(t *testing.T) {
	// Mid-month start: the first window is clamped to the campaign start, the
	// second is a full calendar month clamped to the campaign end.
	ws := Windows(CadenceMonth, d(2026, 6, 15), d(2026, 7, 31), time.UTC)
	if len(ws) != 2 {
		t.Fatalf("got %d windows, want 2", len(ws))
	}
	if !ws[0].Start.Equal(*d(2026, 6, 15)) || !ws[0].End.Equal(*d(2026, 7, 1)) {
		t.Errorf("window 0 = [%v,%v), want [2026-06-15, 2026-07-01)", ws[0].Start, ws[0].End)
	}
	if !ws[1].Start.Equal(*d(2026, 7, 1)) || !ws[1].End.Equal(*d(2026, 8, 1)) {
		t.Errorf("window 1 = [%v,%v), want [2026-07-01, 2026-08-01)", ws[1].Start, ws[1].End)
	}
	if ws[0].Label != "Jun 2026" || ws[1].Label != "Jul 2026" {
		t.Errorf("labels = %q,%q, want Jun 2026,Jul 2026", ws[0].Label, ws[1].Label)
	}
}

func TestWindowsMissingDates(t *testing.T) {
	if ws := Windows(CadenceWeek, nil, d(2026, 7, 31), time.UTC); ws != nil {
		t.Errorf("expected nil windows for missing start, got %v", ws)
	}
}

func TestHorizon(t *testing.T) {
	cases := []struct {
		name    string
		cadence string
		from    *time.Time
		want    *time.Time
	}{
		{"weekly: four weeks, inclusive", CadenceWeek, d(2026, 12, 11), d(2027, 1, 7)},
		{"monthly: the day before the same day next month", CadenceMonth, d(2026, 12, 11), d(2027, 1, 10)},
		{"monthly from the 31st clamps to the short month", CadenceMonth, d(2027, 1, 31), d(2027, 2, 27)},
		{"unknown cadence plans a month", "day", d(2026, 6, 1), d(2026, 6, 30)},
	}
	for _, c := range cases {
		if got := Horizon(c.cadence, *c.from); !got.Equal(*c.want) {
			t.Errorf("%s: Horizon = %s, want %s", c.name, got.Format(time.DateOnly), c.want.Format(time.DateOnly))
		}
	}
}

func TestPlanWindow(t *testing.T) {
	today := *d(2026, 12, 11)
	cases := []struct {
		name       string
		cadence    string
		start, end *time.Time
		from, to   *time.Time
		ok         bool
	}{
		{"dated: the campaign's own dates", CadenceWeek, d(2026, 6, 1), d(2027, 6, 1), d(2026, 6, 1), d(2027, 6, 1), true},
		{"open-ended, launched: from today", CadenceWeek, d(2026, 4, 18), nil, d(2026, 12, 11), d(2027, 1, 7), true},
		{"open-ended, not launched: from the start", CadenceMonth, d(2026, 12, 20), nil, d(2026, 12, 20), d(2027, 1, 19), true},
		{"no start date", CadenceWeek, nil, d(2027, 6, 1), nil, nil, false},
	}
	for _, c := range cases {
		from, to, ok := PlanWindow(c.cadence, c.start, c.end, today)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
			continue
		}
		if ok && (!from.Equal(*c.from) || !to.Equal(*c.to)) {
			t.Errorf("%s: window = %s..%s, want %s..%s", c.name,
				from.Format(time.DateOnly), to.Format(time.DateOnly), c.from.Format(time.DateOnly), c.to.Format(time.DateOnly))
		}
	}
}

func TestThrough(t *testing.T) {
	ws := Through(CadenceWeek, *d(2026, 4, 18), *d(2026, 5, 3), time.UTC) // day 16 → week 3
	if len(ws) != 3 {
		t.Fatalf("got %d windows, want 3", len(ws))
	}
	if last := ws[2]; !last.Start.Equal(*d(2026, 5, 2)) || !last.End.Equal(*d(2026, 5, 9)) {
		t.Errorf("current week = [%v,%v), want the whole [2026-05-02, 2026-05-09)", last.Start, last.End)
	}

	ms := Through(CadenceMonth, *d(2026, 4, 18), *d(2026, 6, 3), time.UTC)
	if len(ms) != 3 || !ms[2].End.Equal(*d(2026, 7, 1)) || ms[2].Label != "Jun 2026" {
		t.Errorf("monthly through Jun 3 = %v, want Apr..Jun with June whole", ms)
	}

	if ws := Through(CadenceWeek, *d(2026, 4, 18), *d(2026, 4, 17), time.UTC); ws != nil {
		t.Errorf("before launch = %v, want nil", ws)
	}

	// The start date keeps its day in a zone behind UTC; only "today" is read there.
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	if ws := Through(CadenceWeek, *d(2026, 4, 18), time.Date(2026, 4, 17, 23, 0, 0, 0, ny), ny); ws != nil {
		t.Errorf("the evening before launch in New York = %v, want nil", ws)
	}
	ws = Through(CadenceWeek, *d(2026, 4, 18), time.Date(2026, 4, 18, 9, 0, 0, 0, ny), ny)
	if len(ws) != 1 || !ws[0].Start.Equal(time.Date(2026, 4, 18, 0, 0, 0, 0, ny)) {
		t.Errorf("launch day in New York = %v, want week 1 from Apr 18 local midnight", ws)
	}
}
