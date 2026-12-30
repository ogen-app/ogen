package models

import (
	"testing"
	"time"
)

func TestJourneyWindowNext(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	day := &JourneyWindow{From: "09:00", To: "17:00"}
	night := &JourneyWindow{From: "22:00", To: "06:00"}
	for _, tc := range []struct {
		name string
		w    *JourneyWindow
		t    string
		want string
	}{
		{"no window", nil, "2026-12-31T03:00:00Z", "2026-12-31T03:00:00Z"},
		{"inside", day, "2026-12-31T10:30:00Z", "2026-12-31T10:30:00Z"},
		{"before it opens", day, "2026-12-31T07:15:00Z", "2026-12-31T09:00:00Z"},
		{"after it closes", day, "2026-12-31T17:00:00Z", "2027-01-01T09:00:00Z"},
		{"overnight, late", night, "2026-12-31T23:00:00Z", "2026-12-31T23:00:00Z"},
		{"overnight, early", night, "2026-12-31T05:59:00Z", "2026-12-31T05:59:00Z"},
		{"overnight, midday", night, "2026-12-31T12:00:00Z", "2026-12-31T22:00:00Z"},
		{"equal bounds", &JourneyWindow{From: "09:00", To: "09:00"}, "2026-12-31T03:00:00Z", "2026-12-31T03:00:00Z"},
		{"other zone", day, "2026-12-31T08:30:00+02:00", "2026-12-31T09:00:00Z"},
	} {
		if got := tc.w.Next(at(tc.t)); !got.Equal(at(tc.want)) {
			t.Errorf("%s: Next(%s) = %s, want %s", tc.name, tc.t, got, tc.want)
		}
	}
}

func TestParseClock(t *testing.T) {
	for in, want := range map[string]int{"00:00": 0, "09:30": 570, "23:59": 1439} {
		if got, ok := ParseClock(in); !ok || got != want {
			t.Errorf("ParseClock(%q) = %d, %v", in, got, ok)
		}
	}
	for _, in := range []string{"", "9:30", "24:00", "12:60", "ab:cd", "12:300"} {
		if _, ok := ParseClock(in); ok {
			t.Errorf("ParseClock(%q) accepted", in)
		}
	}
}

func steps(uids ...string) []JourneyStep {
	out := make([]JourneyStep, len(uids))
	for i, u := range uids {
		out[i] = JourneyStep{UID: u}
	}
	return out
}

func TestJourneyNextStep(t *testing.T) {
	j := &EmailJourney{CurrentVersion: 3, Versions: []JourneyVersion{
		{Version: 1, Steps: steps("a", "b", "c", "d")},
		{Version: 2, Steps: steps("a", "c", "b", "d")},
		// b removed, c replaced by e.
		{Version: 3, Steps: steps("a", "e", "d")},
	}}
	for uid, want := range map[string]string{
		"a": "e",
		// b was at position 2 in version 2, the newest that had it: d holds
		// that position now.
		"b": "d",
		// c was at position 1: its replacement e holds it.
		"c": "e",
		"e": "d",
		"d": "",
		"x": "",
	} {
		got := ""
		if s := j.NextStep(uid); s != nil {
			got = s.UID
		}
		if got != want {
			t.Errorf("NextStep(%s) = %q, want %q", uid, got, want)
		}
	}
	if (&EmailJourney{}).NextStep("a") != nil {
		t.Error("a journey with no version has a next step")
	}
}

func TestJourneyStepKind(t *testing.T) {
	if (&JourneyStep{}).Kind() != EmailKindTransactional || (&JourneyStep{Topic: TopicTipsOnboarding}).Kind() != EmailKindMarketing {
		t.Error("a step with a topic is marketing, one without is transactional")
	}
	if got := (JourneyWait{Days: 2, Hours: 3}).Duration(); got != 51*time.Hour {
		t.Errorf("wait = %s", got)
	}
}
