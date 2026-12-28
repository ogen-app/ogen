package performers

import (
	"testing"
	"time"
)

// Score keeps candidate order and says why a row has no multiple.
func TestScore(t *testing.T) {
	var samples []Sample
	for i, reach := range []int{100, 200, 300} {
		samples = append(samples, Sample{Platform: "LinkedIn", PostID: string(rune('a' + i)), AgeDay: 2, Reach: reach, Interactions: reach / 10})
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cands := []Candidate{
		{PostID: "good", Platform: "LinkedIn", Reach: 200, Likes: 40, EngagementRate: 0.2, PublishedAt: at, AgeDays: 2},
		{PostID: "dark", Platform: "LinkedIn", Reach: 0, Likes: 5, EngagementRate: 0, PublishedAt: at, AgeDays: 2},
		{PostID: "new", Platform: "Threads", Reach: 50, Likes: 5, EngagementRate: 0.1, PublishedAt: at, AgeDays: 2},
	}
	rows := Score(cands, samples, ByEngagementRate)
	if len(rows) != 3 || rows[0].PostID != "good" || rows[1].PostID != "dark" || rows[2].PostID != "new" {
		t.Fatalf("rows = %+v", rows)
	}
	// The platform's usual rate at age 2 is 0.1; 0.2 is twice it.
	if m := rows[0].AgainstTypical; m == nil || *m != 2 || rows[0].Direction != "above" || rows[0].Baseline != "" {
		t.Errorf("good = %v %q %q", m, rows[0].Direction, rows[0].Baseline)
	}
	if rows[1].AgainstTypical != nil || rows[1].Baseline != BaselineNoReach {
		t.Errorf("a post that reached no one = %v %q", rows[1].AgainstTypical, rows[1].Baseline)
	}
	if rows[2].AgainstTypical != nil || rows[2].Baseline != BaselineInsufficient {
		t.Errorf("a platform without history = %v %q", rows[2].AgainstTypical, rows[2].Baseline)
	}
	// On the reach basis no reach is simply a low multiple.
	if r := Score(cands, samples, ByReach)[1]; r.AgainstTypical == nil || r.Baseline != "" {
		t.Errorf("reach basis, no reach = %v %q", r.AgainstTypical, r.Baseline)
	}
}

func TestDirection(t *testing.T) {
	for mult, want := range map[float64]string{1.2: "above", 1.19: "typical", 0.81: "typical", 0.8: "below"} {
		if got := Direction(mult); got != want {
			t.Errorf("Direction(%v) = %q, want %q", mult, got, want)
		}
	}
}
