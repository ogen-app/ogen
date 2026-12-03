package draft_post

import (
	"context"
	"errors"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/threadwriting"
)

// A thread is resolved with its per-post limit; another post type has none.
func TestResolvePlatform_ThreadLimit(t *testing.T) {
	repo := &fakePlatformRepo{platforms: []models.Platform{{
		ID: "x", Name: "X", PostTypes: models.PostTypeMap{"thread": "Thread", "text-post": "Post"},
		TextConstraints: models.TextConstraints{MaxContentChars: 280, PerPostType: map[string]int{"thread": 270}},
	}}}
	for postType, want := range map[string]int{"thread": 270, "text-post": 0} {
		got, err := resolvePlatform(t.Context(), &models.Campaign{}, "x", postType, repo)
		if err != nil {
			t.Fatal(err)
		}
		if got.ThreadLimit != want {
			t.Errorf("%s: thread limit %d, want %d", postType, got.ThreadLimit, want)
		}
	}
}

// The system prompt teaches thread writing only for a thread.
func TestRenderPrompts_ThreadRules(t *testing.T) {
	tmpl := template.Must(template.ParseFS(promptFS, "prompts/draft_post.tmpl"))
	cfg := DraftPostFlowConfig{systemTmpl: tmpl.Lookup("system"), contextTmpl: tmpl.Lookup("context")}
	for name, p := range map[string]resolvedPlatform{
		"thread": {Name: "X", PostType: models.PostTypeThread, ThreadLimit: 280},
		"post":   {Name: "X", PostType: "text-post"},
	} {
		sink := &draftSink{campaign: &models.Campaign{}, platform: p, dates: []string{""}}
		system, _, err := renderPrompts(cfg, sink.promptData(DraftPostRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		if thread := p.thread(); strings.Contains(system, "## Writing a thread") != thread || strings.Contains(system, "*** lines kept") != thread {
			t.Errorf("%s: system prompt =\n%s", name, system)
		}
	}
}

const (
	goodThread = "Hook.\n\n***\n\nSecond.\n\n***\n\nThird."
	oneBlock   = "Hook. Second. Third."
)

// threadSink drafts threads with a fake repair that answers fixed (or fails
// with err) and counts its calls.
func threadSink(fixed string, err error) (*draftSink, *savedPosts, *int) {
	posts, calls := &savedPosts{}, new(int)
	return &draftSink{
		campaign: &models.Campaign{ID: "c1"},
		platform: resolvedPlatform{ID: "x", PostType: models.PostTypeThread, ThreadLimit: 100},
		dates:    []string{"", ""},
		loc:      time.UTC,
		repos:    DraftPostRepos{Posts: posts},
		repair: func(context.Context, string, threadwriting.Report) (string, error) {
			*calls++
			return fixed, err
		},
	}, posts, calls
}

// A good thread is saved as written, with its posts; one written as a block
// is rewritten once and the rewrite saved.
func TestThreadDrafts_Repaired(t *testing.T) {
	sink, posts, calls := threadSink(goodThread, nil)
	sink.add(t.Context(), modelDraft{Title: "good", Content: goodThread})
	sink.add(t.Context(), modelDraft{Title: "block", Content: oneBlock})
	if len(posts.rows) != 1 || len(sink.held) != 1 {
		t.Fatalf("saved %d, held %d before repair", len(posts.rows), len(sink.held))
	}
	sink.repairHeld(t.Context())
	if *calls != 1 || len(posts.rows) != 2 || len(sink.out) != 2 || len(sink.warnings) != 0 {
		t.Fatalf("calls %d, saved %d, out %d, warnings %v", *calls, len(posts.rows), len(sink.out), sink.warnings)
	}
	for _, row := range posts.rows {
		if row.Content != goodThread || len(row.ThreadSegments) != 3 {
			t.Errorf("%s: content %q, %d segments", row.Title, row.Content, len(row.ThreadSegments))
		}
	}
}

// A rewrite that fails, or is no better, keeps the draft, saved with a
// warning rather than dropped.
func TestThreadDrafts_RepairFails(t *testing.T) {
	for name, tc := range map[string]struct {
		fixed string
		err   error
	}{
		"error":     {"", errors.New("boom")},
		"no better": {"Still one block.", nil},
	} {
		sink, posts, calls := threadSink(tc.fixed, tc.err)
		sink.add(t.Context(), modelDraft{Title: "block", Content: oneBlock})
		sink.repairHeld(t.Context())
		if *calls != 1 || len(posts.rows) != 1 || posts.rows[0].Content != oneBlock || len(sink.warnings) != 1 {
			t.Fatalf("%s: calls %d, rows %d, warnings %v", name, *calls, len(posts.rows), sink.warnings)
		}
	}
}

// A rewrite that can't publish never replaces a draft that can: a long
// block the server splits by length beats a rewrite with a post over the
// limit, which manual breaks leave unsplit.
func TestThreadDrafts_KeepsThePublishableDraft(t *testing.T) {
	block := strings.TrimSpace(strings.Repeat("A short sentence here. ", 12))
	sink, posts, calls := threadSink("Hook.\n\n***\n\n"+strings.Repeat("x", 150), nil)
	sink.add(t.Context(), modelDraft{Title: "block", Content: block})
	sink.repairHeld(t.Context())
	if *calls != 1 || len(posts.rows) != 1 || posts.rows[0].Content != block {
		t.Fatalf("calls %d, rows %d", *calls, len(posts.rows))
	}
	if n := len(posts.rows[0].ThreadSegments); n < 2 {
		t.Fatalf("%d segments, want the length split", n)
	}
}

// Held drafts count toward the requested number, so an over-producing model
// can't add more posts through the repair.
func TestThreadDrafts_HeldCountTowardTheCap(t *testing.T) {
	sink, posts, _ := threadSink(goodThread, nil)
	for range 3 {
		sink.add(t.Context(), modelDraft{Title: "block", Content: oneBlock})
	}
	sink.repairHeld(t.Context())
	if len(posts.rows) != 2 {
		t.Fatalf("saved %d, want 2", len(posts.rows))
	}
}

// A draft of another post type is never held or split.
func TestDrafts_NotThreadSavedAsWritten(t *testing.T) {
	sink, posts, calls := threadSink(goodThread, nil)
	sink.platform = resolvedPlatform{ID: "x", PostType: "text-post"}
	sink.add(t.Context(), modelDraft{Title: "post", Content: oneBlock})
	if *calls != 0 || len(posts.rows) != 1 || posts.rows[0].ThreadSegments != nil {
		t.Fatalf("calls %d, rows %d", *calls, len(posts.rows))
	}
}
