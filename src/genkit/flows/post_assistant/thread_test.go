package post_assistant

import (
	"context"
	"strings"
	"testing"

	"github.com/firebase/genkit/go/genkit"

	"github.com/ogen-app/ogen/src/domain/modelconfig"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/domain/viewcontext"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/fakemodel"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/viewresolve"
)

var (
	platformX = models.Platform{ID: "x", Name: "X",
		PostTypes:       models.PostTypeMap{"text-post": "Text post", models.PostTypeThread: "Thread"},
		TextConstraints: models.TextConstraints{MaxContentChars: 280}}
	platformThreads = models.Platform{ID: "threads", Name: "Threads",
		PostTypes:       models.PostTypeMap{"text-post": "Text post", models.PostTypeThread: "Thread"},
		TextConstraints: models.TextConstraints{MaxContentChars: 500}}
	platformLinkedIn = models.Platform{ID: "li", Name: "LinkedIn",
		PostTypes:       models.PostTypeMap{"text-post": "Text post"},
		TextConstraints: models.TextConstraints{MaxContentChars: 3000}}
)

type listedPlatforms struct {
	repository.PlatformRepository
}

func (listedPlatforms) List(context.Context) ([]models.Platform, error) {
	return []models.Platform{platformX, platformThreads, platformLinkedIn}, nil
}

// fakeSplitter is the split service, recording what it was asked to save.
type fakeSplitter struct {
	posts *savedPosts
	opts  []threadsplit.Options
	joins []threadsplit.JoinOptions
	err   error
}

func (f *fakeSplitter) Join(_ context.Context, _ string, opts threadsplit.JoinOptions) (*threadsplit.JoinResult, error) {
	f.joins = append(f.joins, opts)
	if f.err != nil {
		return nil, f.err
	}
	post := *f.posts.post
	post.Content, post.PlatformPostType, post.ThreadSegments = threadsplit.JoinBody(opts.Body), "text-post", models.ThreadSegments{}
	f.posts.post = &post
	return &threadsplit.JoinResult{Post: &post, PreviousVersionNumber: 1, VersionNumber: 2}, nil
}

func (f *fakeSplitter) Split(_ context.Context, _ string, opts threadsplit.Options) (*threadsplit.Result, error) {
	f.opts = append(f.opts, opts)
	if f.err != nil {
		return nil, f.err
	}
	post := *f.posts.post
	body, n, err := threadsplit.Body(opts.Body, 500)
	if err != nil {
		return nil, err
	}
	post.Content, post.PlatformPostType = body, models.PostTypeThread
	f.posts.post = &post
	return &threadsplit.Result{Post: &post, Posts: n, PreviousVersionNumber: 1, VersionNumber: 2}, nil
}

// thread joins posts into one thread body.
func thread(posts ...string) string { return strings.Join(posts, "\n\n***\n\n") }

// fourPostThread is a thread on X whose posts are each well under 280
// characters.
var fourPostThread = thread(
	"Most teams publish on a schedule nobody remembers agreeing to.",
	"The fix is one habit: write the brief before the post.",
	"Then every post has a job, and every job has a deadline.",
	"Try it for a week and see what changes.")

// threadTurn runs one turn on post, in which the orchestrator makes calls
// and then answers, and the writer answers with writes in order.
func threadTurn(t *testing.T, post *models.Post, cfg PostAssistantFlowConfig, calls []fakemodel.Call, writes ...string) (*PostAssistantResponse, *savedPosts, *memVersions, *fakemodel.Model, *fakemodel.Model) {
	t.Helper()
	g := genkit.Init(t.Context())
	posts := &savedPosts{post: post}
	versions := &memVersions{}
	if s, ok := cfg.ThreadSplit.(*fakeSplitter); ok {
		s.posts = posts
	}
	repos := PostAssistantRepos{Posts: posts, Versions: versions, Platforms: listedPlatforms{},
		Campaigns: oneCampaign{c: &models.Campaign{ID: "c1", Name: "Spring"}}}
	pk, err := NewPack(g, cfg, repos)
	if err != nil {
		t.Fatal(err)
	}
	a, err := assistant.Init(g, assistant.FlowConfig{}, assistant.Repos{Messages: &memMessages{}, Proposals: &memProposals{}}, pk)
	if err != nil {
		t.Fatal(err)
	}
	v, err := viewcontext.Parse([]byte(`{"version":1,"screen":"post","scope":{"kind":"post","id":"` + post.ID + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	answers := make([]fakemodel.Turn, len(writes))
	for i, w := range writes {
		answers[i] = fakemodel.Answer(w)
	}
	orchestrator := fakemodel.Define(g, "orchestrator", fakemodel.Tools(calls...), fakemodel.Answer(`{"explanation":"Done.","action":"answered"}`))
	writer := fakemodel.Define(g, "writer", answers...)
	fakemodel.RouteEach(t.Context(), map[fakemodel.Slot]*fakemodel.Model{
		{Flow: modelconfig.FlowAssistant, Slot: modelconfig.SlotOrchestrator}: orchestrator,
		{Flow: modelconfig.FlowAssistant, Slot: modelconfig.SlotWriter}:       writer,
	})
	ctx := context.WithValue(t.Context(), logging.UserIDKey, "u1")
	resp, err := a.Run(ctx, assistant.Request{Instruction: "go", View: &viewresolve.Resolved{View: v}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := resp.Results[PackName].(*PostAssistantResponse)
	return r, posts, versions, orchestrator, writer
}

func xThreadPost() *models.Post {
	return &models.Post{ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "x",
		PlatformPostType: models.PostTypeThread, Content: fourPostThread}
}

// The post block tells the planner and the writer the post is a thread, how
// many posts it has and their limit.
func TestThread_PostBlockDescribesTheThread(t *testing.T) {
	edited := thread("Punchier one.", "Punchier two.", "Punchier three.", "Punchier four.")
	_, _, _, orchestrator, writer := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "make it punchier"}}}, edited)
	want := "This post is a thread on X: 4 posts in one body, with a line holding only *** between posts. Each post may have at most 280 characters"
	if got := lastUserText(orchestrator); !strings.Contains(got, want) {
		t.Fatalf("planner's post block lacks the thread: %q", got)
	}
	if sys := writer.Requests()[0].Messages[0].Text(); !strings.Contains(sys, want) || !strings.Contains(sys, "keep a line holding only *** between posts") {
		t.Fatalf("writer's system prompt lacks the thread rules: %q", sys)
	}
}

// A rewrite that keeps the breaks is saved as written, with the thread's
// posts derived from it, and the writer runs once.
func TestThread_EditKeepsTheBreaks(t *testing.T) {
	edited := thread("Punchier one.", "Punchier two.", "Punchier three.", "Punchier four.")
	r, posts, _, orchestrator, writer := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "make it punchier"}}}, edited)
	if r == nil || r.UpdatedContent != edited {
		t.Fatalf("result = %+v", r)
	}
	if n := len(writer.Requests()); n != 1 {
		t.Fatalf("writer ran %d times, want 1", n)
	}
	saved := posts.saved[len(posts.saved)-1]
	if len(saved.ThreadSegments) != 4 || saved.ThreadSegments[0].Content != "Punchier one." {
		t.Fatalf("thread segments = %+v, want the edit's 4 posts", saved.ThreadSegments)
	}
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, `"posts":4`) || strings.Contains(out, "problems") {
		t.Fatalf("editPost output = %s", out)
	}
}

// A rewrite that lost its breaks is fixed once: the fix is saved when it is
// the better thread.
func TestThread_EditThatLostItsBreaksIsFixedOnce(t *testing.T) {
	merged := "Punchier one. Punchier two. Punchier three. Punchier four."
	fixed := thread("Punchier one.", "Punchier two.", "Punchier three.", "Punchier four.")
	r, posts, _, _, writer := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "translate to Spanish"}}}, merged, fixed)
	if n := len(writer.Requests()); n != 2 {
		t.Fatalf("writer ran %d times, want the rewrite and one fix", n)
	}
	if fix := writer.Requests()[1]; !strings.Contains(fix.Messages[len(fix.Messages)-1].Text(), "no *** lines between posts") {
		t.Fatalf("the fix wasn't told the problem: %q", fix.Messages[len(fix.Messages)-1].Text())
	}
	if r == nil || r.UpdatedContent != fixed || posts.post.Content != fixed || len(posts.post.ThreadSegments) != 4 {
		t.Fatalf("result = %+v, saved = %q", r, posts.post.Content)
	}
}

// A post still over the limit after the fix is saved, the better of the two,
// and named in the result rather than hidden.
func TestThread_EditStillOverTheLimitIsNamed(t *testing.T) {
	long := strings.Repeat("Far too long for one post on X. ", 12)
	first := thread("One.", long, long, "Four.")
	fix := thread("One.", long, "Three.", "Four.")
	r, posts, _, orchestrator, _ := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "expand posts 2 and 3"}}}, first, fix)
	if posts.post.Content != fix {
		t.Fatalf("saved %q, want the fix, which has one long post fewer", posts.post.Content)
	}
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, "post 2 is longer than 280 characters") {
		t.Fatalf("editPost output doesn't name the post: %s", out)
	}
	if r == nil || !strings.Contains(r.Explanation, "post 2 is longer than 280 characters") {
		t.Fatalf("result = %+v", r)
	}
}

// A single post is edited as before: no thread rules, no check.
func TestThread_SinglePostEditIsUnchanged(t *testing.T) {
	post := &models.Post{ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "x", PlatformPostType: "text-post", Content: "Old."}
	r, posts, _, orchestrator, writer := threadTurn(t, post, PostAssistantFlowConfig{},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "punchier"}}}, "New.")
	if r == nil || r.UpdatedContent != "New." || len(writer.Requests()) != 1 || len(posts.post.ThreadSegments) != 0 {
		t.Fatalf("result = %+v, segments = %+v", r, posts.post.ThreadSegments)
	}
	if strings.Contains(lastUserText(orchestrator), "## Thread") {
		t.Fatal("a single post's block mentions a thread")
	}
}

// "Turn this into a thread": the writer writes a thread with the thread
// rules, and the split service saves it, with its note, as the assistant.
func TestThread_RewriteAsThread(t *testing.T) {
	body := strings.TrimSpace(strings.Repeat("A single long Threads post that says one thing at length. ", 16))
	post := &models.Post{ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "threads", PlatformPostType: "text-post", Content: body}
	written := thread("The hook that makes you read on.", "The first idea, in a post of its own.", "The second idea, and what to do about it.")
	splitter := &fakeSplitter{}
	r, _, _, orchestrator, writer := threadTurn(t, post, PostAssistantFlowConfig{ThreadSplit: splitter},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "turn this into a thread", "mode": "thread"}}}, written)

	prompt := writer.Requests()[0].Messages[len(writer.Requests()[0].Messages)-1].Text()
	if !strings.Contains(prompt, "Rewrite the post as a thread on Threads") || !strings.Contains(prompt, "within 500 characters") {
		t.Fatalf("writer wasn't asked for a thread: %q", prompt)
	}
	if len(splitter.opts) != 1 || splitter.opts[0].Body != written || splitter.opts[0].Note != rewriteNote || splitter.opts[0].Trigger != threadsplit.TriggerAssistant {
		t.Fatalf("split options = %+v", splitter.opts)
	}
	// The split refuses a post changed since the writer read it.
	if src := splitter.opts[0].Source; src == nil || src.Content != body || src.PlatformID != "threads" {
		t.Fatalf("split source = %+v, want the body the writer rewrote", src)
	}
	if r == nil || r.Action != actionEdited || r.UpdatedContent != written || !r.SaveVersion || r.VersionNote != rewriteNote {
		t.Fatalf("result = %+v", r)
	}
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, `"posts":3`) {
		t.Fatalf("editPost output = %s", out)
	}
}

// Thread mode refuses a thread, and a platform that doesn't publish threads,
// before the writer runs.
func TestThread_RewriteAsThreadRefusals(t *testing.T) {
	for name, post := range map[string]*models.Post{
		"already a thread": xThreadPost(),
		"LinkedIn":         {ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "li", PlatformPostType: "text-post", Content: "A post."},
	} {
		t.Run(name, func(t *testing.T) {
			splitter := &fakeSplitter{}
			_, _, _, orchestrator, writer := threadTurn(t, post, PostAssistantFlowConfig{ThreadSplit: splitter},
				[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "make it a thread", "mode": "thread"}}})
			if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, `"status":"refused"`) {
				t.Fatalf("editPost output = %s", out)
			}
			if len(writer.Requests()) != 0 || len(splitter.opts) != 0 {
				t.Fatal("the writer or the split ran")
			}
		})
	}
}

// A rewrite that fits one post is refused by the split, and nothing is
// saved.
func TestThread_RewriteThatFitsOnePostIsRefused(t *testing.T) {
	post := &models.Post{ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "threads", PlatformPostType: "text-post", Content: "A post."}
	splitter := &fakeSplitter{err: threadsplit.ErrFitsOnePost}
	r, posts, _, orchestrator, _ := threadTurn(t, post, PostAssistantFlowConfig{ThreadSplit: splitter},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "make it a thread", "mode": "thread"}}}, "Short.", "Still short.")
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, "fits in a single post") {
		t.Fatalf("editPost output = %s", out)
	}
	if r != nil || len(posts.saved) != 0 {
		t.Fatalf("result = %+v, saved = %+v", r, posts.saved)
	}
}

// "Make it one post": the writer writes one post within the platform's
// limit, and the split service joins the thread with it, as the assistant.
func TestThread_JoinIntoOnePost(t *testing.T) {
	splitter := &fakeSplitter{}
	r, posts, _, orchestrator, writer := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{ThreadSplit: splitter},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "merge it into one tweet", "mode": "single"}}},
		"Write the brief before the post, and every post gets a job.")

	if n := len(writer.Requests()); n != 1 {
		t.Fatalf("writer ran %d times, want 1 with no thread repair", n)
	}
	prompt := writer.Requests()[0].Messages[len(writer.Requests()[0].Messages)-1].Text()
	if !strings.Contains(prompt, "Rewrite the thread as one X post") || !strings.Contains(prompt, "within 280 characters") {
		t.Fatalf("writer wasn't asked for one post: %q", prompt)
	}
	if len(splitter.joins) != 1 {
		t.Fatalf("joins = %+v", splitter.joins)
	}
	j := splitter.joins[0]
	if j.Body != "Write the brief before the post, and every post gets a job." || j.Note != threadsplit.JoinNote || j.Trigger != threadsplit.TriggerAssistant {
		t.Fatalf("join options = %+v", j)
	}
	if j.Source == nil || j.Source.Content != fourPostThread || j.Source.PlatformID != "x" {
		t.Fatalf("join source = %+v, want the thread the writer rewrote", j.Source)
	}
	if posts.post.PlatformPostType != "text-post" {
		t.Fatalf("post type = %q", posts.post.PlatformPostType)
	}
	if r == nil || r.Action != actionEdited || r.UpdatedContent != j.Body || !r.SaveVersion || r.VersionNote != threadsplit.JoinNote {
		t.Fatalf("result = %+v", r)
	}
	if out := toolOutput(t, orchestrator, "editPost"); strings.Contains(out, "posts") || strings.Contains(out, "problems") {
		t.Fatalf("editPost output = %s", out)
	}
}

// A joined post still over the platform's limit is saved and named.
func TestThread_JoinStillOverTheLimitIsNamed(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("Far too long for one post on X. ", 12))
	splitter := &fakeSplitter{}
	_, _, _, orchestrator, _ := threadTurn(t, xThreadPost(), PostAssistantFlowConfig{ThreadSplit: splitter},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "one post please", "mode": "single"}}}, long)
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, "one X post holds at most 280") {
		t.Fatalf("editPost output doesn't name the length: %s", out)
	}
}

// Single mode refuses a post that is no thread, before the writer runs.
func TestThread_JoinRefusesASinglePost(t *testing.T) {
	post := &models.Post{ID: "p1", CampaignID: "c1", Status: models.PostStatusDraft, PlatformID: "x", PlatformPostType: "text-post", Content: "A post."}
	splitter := &fakeSplitter{}
	_, _, _, orchestrator, writer := threadTurn(t, post, PostAssistantFlowConfig{ThreadSplit: splitter},
		[]fakemodel.Call{{Name: "editPost", Input: map[string]any{"instruction": "one post", "mode": "single"}}})
	if out := toolOutput(t, orchestrator, "editPost"); !strings.Contains(out, `"status":"refused"`) {
		t.Fatalf("editPost output = %s", out)
	}
	if len(writer.Requests()) != 0 || len(splitter.joins) != 0 {
		t.Fatal("the writer or the join ran")
	}
}

func TestAdaptsAsThread(t *testing.T) {
	long := strings.Repeat("A LinkedIn post that runs well past what X takes. ", 24)
	src := &models.Post{PlatformPostType: "text-post", Content: long}
	if platforms.VisibleLen(long) < 1100 {
		t.Fatalf("source is %d characters", platforms.VisibleLen(long))
	}
	cases := []struct {
		name string
		src  *models.Post
		p    *models.Platform
		want bool
	}{
		{"long post to X", src, &platformX, true},
		{"long post to Threads", src, &platformThreads, true},
		{"short post to X", &models.Post{PlatformPostType: "text-post", Content: "Short."}, &platformX, false},
		{"a thread is cloned as one", &models.Post{PlatformPostType: models.PostTypeThread, Content: long}, &platformX, false},
		{"platform without threads", src, &platformLinkedIn, false},
		{"unknown platform", src, nil, false},
		{"a type X lacks counts as a text post", &models.Post{PlatformPostType: "article", Content: long}, &platformX, true},
	}
	for _, tc := range cases {
		if got := threadsplit.SplitsOnCopy(tc.src, tc.p); got != tc.want {
			t.Errorf("%s: adaptsAsThread = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// An adapted copy that fits one post is no thread: a thread of one post
// can't publish.
func TestSinglePost(t *testing.T) {
	fenced := "Our config:\n```yaml\n---\nkey: v\n```"
	cases := map[string]struct {
		body, post string
		single     bool
	}{
		"one short post":                 {"Short and done.", "Short and done.", true},
		"a divider with nothing after":   {"Only one.\n\n***\n\n", "Only one.", true},
		"a divider before it":            {"***\n\nOnly one.", "Only one.", true},
		"a --- in a code block stays":    {fenced, fenced, true},
		"two posts":                      {thread("One.", "Two."), "", false},
		"one long post, split by length": {strings.Repeat("Too long for one X post. ", 20), "", false},
	}
	for name, tc := range cases {
		post, single := singlePost(tc.body, 280)
		if single != tc.single || single && post != tc.post {
			t.Errorf("%s: singlePost = %q, %v; want %q, %v", name, post, single, tc.post, tc.single)
			continue
		}
		// A single post passes the ready check: no divider lines left.
		if single {
			p := &models.Post{PlatformPostType: "text-post", Content: post}
			for _, e := range platforms.ValidatePostType(p, &platformX, nil) {
				if e.Rule == platforms.RuleThreadBreaksInSinglePost {
					t.Errorf("%s: single post %q still fails %s", name, post, e.Rule)
				}
			}
		}
	}
}

func TestAdaptInstruction(t *testing.T) {
	if got := adaptInstruction("X", "keep it short", shapeAsIs, 0); strings.Contains(got, "thread") || !strings.Contains(got, "keep it short") {
		t.Fatalf("single-post instruction = %q", got)
	}
	got := adaptInstruction("X", "", shapeThread, 280)
	if !strings.Contains(got, "Write it as a thread on X") || !strings.Contains(got, "within 280 characters") || !strings.Contains(got, "a line holding only ***") {
		t.Fatalf("thread instruction = %q", got)
	}
	got = adaptInstruction("LinkedIn", "", shapeSingle, 3000)
	if !strings.Contains(got, "one LinkedIn post") || !strings.Contains(got, "no line holding only ***") || !strings.Contains(got, "within 3000 characters") {
		t.Fatalf("one-post instruction = %q", got)
	}
}

// Every pair of source and target gets the rules of what the copy will be.
func TestCloneShape(t *testing.T) {
	long := strings.Repeat("A LinkedIn post that runs well past what X takes. ", 24)
	single := &models.Post{PlatformPostType: "text-post", Content: long}
	short := &models.Post{PlatformPostType: "text-post", Content: "Short."}
	threadPost := &models.Post{PlatformPostType: models.PostTypeThread, Content: fourPostThread}
	cases := []struct {
		name       string
		src        *models.Post
		p          *models.Platform
		targetType string
		shape      adaptShape
		limit      int
	}{
		{"a long post to X becomes a thread", single, &platformX, "", shapeThread, 280},
		{"a short post to X stays one", short, &platformX, "", shapeAsIs, 0},
		{"a short post asked to be a thread on Threads", short, &platformThreads, models.PostTypeThread, shapeThread, 500},
		{"a long post asked to be a text post stays one", single, &platformX, "text-post", shapeAsIs, 0},
		{"a thread to Threads stays a thread with Threads' limit", threadPost, &platformThreads, "", shapeThread, 500},
		{"a thread to LinkedIn is one post", threadPost, &platformLinkedIn, "", shapeSingle, 3000},
		{"a thread asked to be a text post on X is one post", threadPost, &platformX, "text-post", shapeSingle, 280},
		{"a thread asked to be a thread where none publish is one post", threadPost, &platformLinkedIn, models.PostTypeThread, shapeSingle, 3000},
		{"a thread to an unknown platform is one post", threadPost, nil, "", shapeSingle, 0},
	}
	for _, tc := range cases {
		if shape, limit := cloneShape(tc.src, tc.p, tc.targetType); shape != tc.shape || limit != tc.limit {
			t.Errorf("%s: cloneShape = %v, %d; want %v, %d", tc.name, shape, limit, tc.shape, tc.limit)
		}
	}
}
