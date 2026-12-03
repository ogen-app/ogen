package post_assistant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/threadwriting"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// modeThread is editPost's mode that rewrites a single post as a thread.
const modeThread = "thread"

// rewriteNote is the version note of a post rewritten as a thread.
const rewriteNote = "Rewritten as a thread"

// ThreadSplitter makes a post a thread; *threadsplit.Service is one.
type ThreadSplitter interface {
	Split(ctx context.Context, postID string, opts threadsplit.Options) (*threadsplit.Result, error)
}

// threadTarget is a thread the writer writes: its platform's name and the
// most characters one of its posts may have (0 when unknown).
type threadTarget struct {
	platform string
	limit    int
}

// platformByID is the platform with id among the turn's platforms, or nil.
func (st *requestState) platformByID(id string) *models.Platform {
	for i := range st.platforms {
		if st.platforms[i].ID == id {
			return &st.platforms[i]
		}
	}
	return nil
}

// takesThreads reports whether p publishes thread posts.
func takesThreads(p *models.Platform) bool {
	if p == nil {
		return false
	}
	_, ok := p.PostTypes[models.PostTypeThread]
	return ok && update.ThreadLimitOf(p) > 0
}

// threadOf is the thread the post is, or nil when it is a single post.
func (st *requestState) threadOf(post *models.Post) *threadTarget {
	if !post.IsThread() {
		return nil
	}
	p := st.platformByID(post.PlatformID)
	if p == nil {
		return &threadTarget{platform: "this platform"}
	}
	return &threadTarget{platform: p.Name, limit: update.ThreadLimitOf(p)}
}

// fitThread checks a thread the writer wrote and, when it lost its breaks or
// a post is over the limit, has the writer fix it once. It returns the better
// of the two bodies and what is still wrong with it.
func fitThread(ctx context.Context, st *requestState, content string, t *threadTarget) (string, []string) {
	r := threadwriting.Check(content, t.limit)
	if r.OK() {
		return content, nil
	}
	fixed, err := generateCopy(ctx, st, threadwriting.RepairSystem(t.platform, t.limit), threadwriting.RepairPrompt(content, r), false)
	if err != nil {
		slog.WarnContext(ctx, "thread repair failed; keeping the first rewrite", logging.AttrComponent, logComponent, "post_id", st.postID, logging.AttrError, err)
		return content, r.Problems()
	}
	if fixed = threadwriting.RepairReply(fixed); fixed != "" {
		if fr := threadwriting.Check(fixed, t.limit); fr.Better(r) {
			content, r = fixed, fr
		}
	}
	return content, r.Problems()
}

// threadInstruction asks the writer to rewrite the post as a thread on
// platform, with posts of at most limit characters.
func threadInstruction(instruction, platform string, limit int) string {
	return instruction + "\n\nRewrite the post as a thread on " + platform +
		": open with a hook, then one idea per post, keeping what the post says.\n\n" +
		threadwriting.Rules(platform, limit)
}

// rewriteAsThread is editPost's thread mode: the writer rewrites a single
// post as a thread for its platform, and the split service saves it as one,
// so the type change, the version holding the post as it was and the thread's
// version are written together, and restoring the first undoes it.
func rewriteAsThread(ctx context.Context, st *requestState, instruction, note string) (*EditPostOutput, error) {
	if st.threadSplit == nil {
		return nil, assistantkit.Refused("rewriting a post as a thread is not available")
	}
	post, err := st.repos.Posts.GetByID(ctx, st.postID)
	if err != nil {
		return nil, writeErr(err, "load post")
	}
	if post.IsThread() {
		return nil, assistantkit.Refused("this post is already a thread; call editPost in edit mode with the change, and its breaks are kept")
	}
	p := st.platformByID(post.PlatformID)
	if !takesThreads(p) {
		return nil, assistantkit.Refused("this post's platform doesn't publish threads; clone it to X or Threads to make a thread there")
	}
	t := &threadTarget{platform: p.Name, limit: update.ThreadLimitOf(p)}

	content, err := runWriter(ctx, st, threadInstruction(instruction, t.platform, t.limit), true)
	if err != nil {
		return nil, fmt.Errorf("write content: %w", err)
	}
	if content == "" {
		return nil, fmt.Errorf("the writer produced no content")
	}
	content, _ = fitThread(ctx, st, content, t)

	note = cmp.Or(note, rewriteNote)
	res, err := st.threadSplit.Split(ctx, st.postID, threadsplit.Options{
		Actor: st.actor, Trigger: threadsplit.TriggerAssistant, Body: content, Note: note,
		Source: &threadsplit.Source{Content: post.Content, PlatformID: post.PlatformID},
	})
	if err != nil {
		return nil, splitToolError(err)
	}
	st.content = res.Post.Content
	invalidateContextCache(st.postID)
	assistantkit.Touch(ctx, "post", st.postID)

	// The split adds a break inside a post still over the limit, so only
	// what that couldn't fix is left to report.
	problems := threadwriting.Check(res.Post.Content, t.limit).Problems()
	st.editResult = &editResult{Content: res.Post.Content, SaveVersion: true, Note: note, Problems: problems}
	return &EditPostOutput{OK: true, Chars: len(res.Post.Content), Posts: res.Posts, Problems: problems}, nil
}

// splitToolError turns the split service's rejections into refusals the model
// relays; anything else aborts the turn.
func splitToolError(err error) error {
	if e, ok := errors.AsType[*threadsplit.TooLongError](err); ok {
		return assistantkit.Refused(e.Error() + "; ask the writer for a shorter thread")
	}
	switch {
	case errors.Is(err, threadsplit.ErrPostNotFound):
		return assistantkit.Refused(postRemoved)
	case errors.Is(err, threadsplit.ErrNotEditable):
		return assistantkit.Refused("this post is scheduled or published, so its content is locked; unschedule it first")
	case errors.Is(err, threadsplit.ErrNoBody):
		return assistantkit.Refused("this post has no body yet; write it first, then make it a thread")
	case errors.Is(err, threadsplit.ErrNoPostType):
		return assistantkit.Refused("this post has no post type yet; the user picks one in the editor first")
	case errors.Is(err, threadsplit.ErrAlreadyThread):
		return assistantkit.Refused("this post is already a thread")
	case errors.Is(err, threadsplit.ErrThreadsUnsupported):
		return assistantkit.Refused("this post's platform doesn't publish threads")
	case errors.Is(err, threadsplit.ErrFitsOnePost):
		return assistantkit.Refused("the rewrite fits in a single post, so the post was left as it is")
	case errors.Is(err, threadsplit.ErrPostChanged):
		return assistantkit.Refused(err.Error())
	}
	return err
}

// adaptsAsThread reports whether cloning src to p should make a thread: p
// publishes threads, src is a single post, and its text is longer than one
// post of the type the clone would have on p.
func adaptsAsThread(src *models.Post, p *models.Platform) bool {
	if src.IsThread() || !takesThreads(p) {
		return false
	}
	postType := src.PlatformPostType
	if _, ok := p.PostTypes[postType]; !ok {
		postType = "text-post"
	}
	limit := p.TextConstraints.ContentLimitFor(postType)
	return limit > 0 && platforms.VisibleLen(src.Content) > limit
}

// singlePost reports whether body, split as the server splits a thread with
// posts of at most limit characters, holds only one post, and returns that
// post. A divider line around it would fail a single post's publish check,
// so the post comes without any.
func singlePost(body string, limit int) (string, bool) {
	segs := platforms.SplitThread(body, limit)
	if len(segs) != 1 {
		return body, false
	}
	return segs[0].Content, true
}

// adaptInstruction asks the writer to adapt the post for platform, as a
// thread of posts of at most limit characters when asThread is set.
func adaptInstruction(platform, steer string, asThread bool, limit int) string {
	instr := fmt.Sprintf("Adapt the current post for the %s platform, following its conventions (length, tone, formatting, links). Output the full adapted post.", platform)
	if steer != "" {
		instr += " " + steer
	}
	if asThread {
		instr += "\n\nThe post is too long for one " + platform + " post, so write it as a thread.\n\n" + threadwriting.Rules(platform, limit)
	}
	return instr
}
