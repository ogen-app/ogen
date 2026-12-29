package post_assistant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/firebase/genkit/go/genkit"

	"github.com/ogen-app/ogen/src/domain/models"
)

// The post block lists every post of the message: its platform, account,
// status, date and whether it is behind the original.
func TestBuildPieceContext(t *testing.T) {
	f := newSetFixture()
	f.post("o", "pLI", "li1", models.PostStatusPublished, "The launch.")
	a := f.post("a", "pX", "x1", models.PostStatusDraft, "Launch on X.")
	a.ScheduledAt = new(time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC))
	f.post("b", "pX", "", models.PostStatusScheduled, "Second X post.")
	f.link("o", "a", "b")
	f.posts.behind["a"] = true

	original, _ := f.posts.GetByID(t.Context(), "o")
	block := buildPieceContext(t.Context(), original, f.repos(), setPlatforms)
	for _, want := range []string{
		"## On 2 platforms",
		"This post is the original, with 2 adaptations written from it",
		"- o: LinkedIn, Marta Diaz, published, no date, original (this post)",
		"- a: X, @acme, draft, Thu Dec 31, 09:00, behind the original (changed Sun Dec 20)",
		"- b: X, no account, scheduled, no date\n",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block lacks %q:\n%s", want, block)
		}
	}

	adaptation, _ := f.posts.GetByID(t.Context(), "a")
	block = buildPieceContext(t.Context(), adaptation, f.repos(), setPlatforms)
	if !strings.Contains(block, "This post is an adaptation of the original (o)") || !strings.Contains(block, "behind the original (changed Sun Dec 20) (this post)") {
		t.Errorf("an adaptation's block:\n%s", block)
	}

	solo := f.post("solo", "pLI", "li1", models.PostStatusDraft, "Alone.")
	if block := buildPieceContext(t.Context(), solo, f.repos(), setPlatforms); block != "" {
		t.Errorf("a post in no set has a section:\n%s", block)
	}
}

// The section is read each turn, outside the cached context: a member's
// status change since the last turn shows.
func TestBegin_PieceSectionIsNotCached(t *testing.T) {
	f := newSetFixture()
	f.post("o", "pLI", "li1", models.PostStatusDraft, "The launch.")
	f.post("a", "pX", "x1", models.PostStatusDraft, "Launch on X.")
	f.link("o", "a")
	p, err := loadPrompts()
	if err != nil {
		t.Fatal(err)
	}
	g := genkit.Init(t.Context())
	turn := func() string {
		t.Helper()
		_, block, err := beginOn(context.Background(), g, f.config(), f.repos(), p, "o", false)
		if err != nil {
			t.Fatal(err)
		}
		return block
	}
	if block := turn(); !strings.Contains(block, "- a: X, @acme, draft") {
		t.Fatalf("first turn:\n%s", block)
	}
	f.posts.posts["a"].Status = models.PostStatusPublished
	if block := turn(); !strings.Contains(block, "- a: X, @acme, published") {
		t.Fatalf("the member's new status isn't shown:\n%s", block)
	}
}
