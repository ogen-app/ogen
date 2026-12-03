package threadwriting

import (
	"slices"
	"strings"
	"testing"
)

func TestRules(t *testing.T) {
	r := Rules("X", 280)
	for _, want := range []string{"thread on X", "only ***", "within 280 characters", "3 to 8 posts"} {
		if !strings.Contains(r, want) {
			t.Errorf("rules miss %q:\n%s", want, r)
		}
	}
	if strings.Contains(Rules("X", 0), "characters, counted") {
		t.Error("an unknown limit is still stated")
	}
}

func TestCheck(t *testing.T) {
	long := strings.Repeat("word ", 30)
	cases := map[string]struct {
		body       string
		ok         bool
		noDividers bool
		over       []int
	}{
		"thread":            {"Hook.\n\n***\n\nSecond.\n\n***\n\nThird.", true, false, nil},
		"dashes divide too": {"Hook.\n---\nSecond.", true, false, nil},
		"one block":         {"Hook. Second. Third.", false, true, nil},
		"one long block":    {long, false, true, []int{1}},
		"post over limit":   {"Hook.\n\n***\n\n" + long, false, false, []int{2}},
		"lone divider":      {"Hook.\n\n***", false, false, nil},
		"bold is no break":  {"**Hook.**\nSecond.", false, true, nil},
		"markdown not counted": {
			"**" + strings.Repeat("a", 100) + "**\n\n***\n\nSecond.", true, false, nil,
		},
	}
	for name, tc := range cases {
		r := Check(tc.body, 100)
		if r.OK() != tc.ok || r.NoDividers != tc.noDividers || !slices.Equal(r.Over, tc.over) {
			t.Errorf("%s: ok %v, no dividers %v, over %v; problems %q", name, r.OK(), r.NoDividers, r.Over, r.Problems())
		}
	}
}

func TestCheck_TooManyPosts(t *testing.T) {
	body := strings.TrimSuffix(strings.Repeat("Post.\n***\n", 30), "\n***\n")
	r := Check(body, 0)
	if r.OK() || r.Posts != 30 {
		t.Fatalf("posts %d, problems %q", r.Posts, r.Problems())
	}
}

func TestReport_Better(t *testing.T) {
	block := strings.Repeat("A short sentence here. ", 12)
	overPost := "Hook.\n\n***\n\n" + strings.Repeat("x", 150)
	good := "Hook.\n\n***\n\nSecond."
	twoOver := "Hook.\n\n***\n\n" + strings.Repeat("x", 150) + "\n\n***\n\n" + strings.Repeat("y", 150)
	cases := []struct {
		name    string
		r, than string
		better  bool
	}{
		{"unpublishable rewrite of a publishable block", overPost, block, false},
		{"publishable block over an unpublishable one", block, overPost, true},
		{"clean thread over a block", good, block, true},
		{"block over a clean thread", block, good, false},
		{"same body", good, good, false},
		{"one post over the limit over two", overPost, twoOver, true},
		{"two posts over the limit over one", twoOver, overPost, false},
	}
	for _, tc := range cases {
		if got := Check(tc.r, 100).Better(Check(tc.than, 100)); got != tc.better {
			t.Errorf("%s: better = %v", tc.name, got)
		}
	}
}

func TestRepairPrompt(t *testing.T) {
	body := "Hook. Second."
	p := RepairPrompt(body, Check(body, 100))
	if !strings.Contains(p, "no *** lines") || !strings.Contains(p, "<thread>\n"+body+"\n</thread>") {
		t.Fatalf("prompt = %q", p)
	}
	if got := RepairReply(" <thread>\nHook.\n***\nTwo.\n</thread>\n"); got != "Hook.\n***\nTwo." {
		t.Fatalf("reply = %q", got)
	}
	if s := RepairSystem("Threads", 500); !strings.Contains(s, "within 500 characters") || !strings.Contains(s, "body only") {
		t.Fatalf("system = %q", s)
	}
}
