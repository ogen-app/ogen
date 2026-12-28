package post_assistant

import (
	"context"
	"fmt"
	"strings"

	"github.com/firebase/genkit/go/genkit"

	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// Usage features of the writer outside a turn.
const (
	usageAdapt     = "post_adapt"
	usageCarryOver = "post_carry_over"
)

// Adapter writes post postID's copy for platform platformID, as clonePost
// would, and returns it with the post type it is (postType, or a thread for
// a long post where threads are published). It saves nothing.
type Adapter func(ctx context.Context, postID, platformID, postType string) (content, resolvedPostType string, err error)

// NewAdapter returns the post pack's writer as an Adapter, over the same
// config and repositories as NewPack.
func NewAdapter(g *genkit.Genkit, cfg PostAssistantFlowConfig, repos PostAssistantRepos) (Adapter, error) {
	p, err := loadPrompts()
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, postID, platformID, postType string) (string, string, error) {
		ctx, _, err := beginOn(ctx, g, cfg, repos, p, postID, false)
		if err != nil {
			return "", "", err
		}
		st := getRequestState(ctx)
		// The copy lands in a new draft, not in a thread.
		st.onEvent = nil
		st.usageFeature = usageAdapt
		return adaptCopy(ctx, st, platformID, "", postType, "")
	}, nil
}

// Carrier writes the changes of an original into adaptation postID, in the
// adaptation's own wording, and returns its whole new text. It saves
// nothing.
type Carrier func(ctx context.Context, postID string, changes []textdiff.Change) (string, error)

// NewCarrier returns the post pack's writer as a Carrier, over the same
// config and repositories as NewPack.
func NewCarrier(g *genkit.Genkit, cfg PostAssistantFlowConfig, repos PostAssistantRepos) (Carrier, error) {
	p, err := loadPrompts()
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, postID string, changes []textdiff.Change) (string, error) {
		ctx, _, err := beginOn(ctx, g, cfg, repos, p, postID, false)
		if err != nil {
			return "", err
		}
		st := getRequestState(ctx)
		st.onEvent = nil
		st.usageFeature = usageCarryOver
		post, err := st.repos.Posts.GetByID(ctx, postID)
		if err != nil {
			return "", writeErr(err, "load post")
		}
		platform := st.platformByID(post.PlatformID)
		name := "this platform"
		if platform != nil {
			name = platform.Name
		}
		var thread *threadTarget
		limit := 0
		if post.IsThread() {
			limit = update.ThreadLimitOf(platform)
			thread = &threadTarget{platform: name, limit: limit}
		} else if platform != nil {
			limit = platform.TextConstraints.ContentLimitFor(post.PlatformPostType)
		}
		content, err := runWriter(ctx, st, carryInstruction(changes, name, post.IsThread(), limit), false)
		if err != nil {
			return "", fmt.Errorf("carry the change over: %w", err)
		}
		if content == "" {
			return "", fmt.Errorf("carry the change over: the writer produced no content")
		}
		if thread != nil {
			content, _ = fitThread(ctx, st, content, thread)
			return content, nil
		}
		return threadsplit.JoinBody(content), nil
	}, nil
}

// carryInstruction asks the writer to bring only the original's changes into
// this post, in its own wording for platform, keeping every other line.
func carryInstruction(changes []textdiff.Change, platform string, thread bool, limit int) string {
	var b strings.Builder
	b.WriteString("This post is an adaptation of another post for " + platform + ". The original post changed. " +
		"Carry over only these changes into this post, in this post's own wording and for " + platform +
		", and keep every other line of this post exactly as it is. Output the full post.\n")
	for i, c := range changes {
		fmt.Fprintf(&b, "\nChange %d:\n", i+1)
		if len(c.Before) > 0 {
			b.WriteString("The original no longer says:\n")
			for _, l := range c.Before {
				b.WriteString("> " + l + "\n")
			}
		}
		if len(c.After) > 0 {
			b.WriteString("The original now says:\n")
			for _, l := range c.After {
				b.WriteString("> " + l + "\n")
			}
		}
	}
	switch {
	case thread:
		b.WriteString("\nThis post is a thread; keep its breaks between posts and every post within the limit.")
		if limit > 0 {
			fmt.Fprintf(&b, " Each post holds at most %d characters.", limit)
		}
	case limit > 0:
		fmt.Fprintf(&b, "\nKeep it within %d characters.", limit)
	}
	return b.String()
}
