// Package threadwriting teaches a writer to write a thread post, and checks
// what it wrote. A thread is one body with a divider line between its posts;
// the server splits it with platforms.SplitThread, and a body without
// dividers is cut by length wherever the limit falls.
package threadwriting

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
)

// Divider is the line a writer puts between the posts of a thread: the
// thematic break the editor writes for a divider.
const Divider = "***"

// MinPosts and MaxPosts are the length a writer aims for.
const (
	MinPosts = 3
	MaxPosts = 8
)

// Rules is the prompt block that teaches thread writing for a platform whose
// posts allow limit characters each; a limit <= 0 leaves the limit out.
func Rules(platformName string, limit int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Writing a thread\nThis post is a thread on %s: several short posts published one after another, each a reply to the one before.\n", platformName)
	fmt.Fprintf(&b, "- Write the whole thread as one body, with a line holding only %s between posts and a blank line on each side of it. Never put %s anywhere else.\n", Divider, Divider)
	if limit > 0 {
		fmt.Fprintf(&b, "- Keep every post within %d characters, counted without Markdown. Aim well under it, so no post has to be cut.\n", limit)
	}
	fmt.Fprintf(&b, "- Write %d to %d posts. Post 1 is the hook: it must make sense on its own, since many readers see only it.\n", MinPosts, MaxPosts)
	b.WriteString("- Break where a person would: after a complete thought, never mid-sentence or mid-list. Each post reads well on its own.\n")
	b.WriteString("- Don't number the posts (\"1/5\") and don't announce the thread (\"a thread 🧵\") unless the brand voice calls for it.")
	return b.String()
}

// Report is what Check found in a thread body.
type Report struct {
	// Posts is how many posts the body splits into.
	Posts int
	// NoDividers is set when the body has no divider line, so the server
	// would split it by length.
	NoDividers bool
	// Over lists the posts (1-based) longer than the limit.
	Over []int
	// Limit is the per-post limit checked against; 0 when unknown.
	Limit int
	// MaxPosts is the most posts the platform takes in one thread.
	MaxPosts int
	// Publishable is set when the posts the server saves, split by length
	// where the body has no dividers, pass the thread checks.
	Publishable bool
}

// Check splits body the way the server does and reports what would make it
// a poor thread: no dividers, a post over limit, fewer than two posts, or
// more than the platform takes.
func Check(body string, limit int) Report {
	segs := platforms.SplitThread(body, 0)
	r := Report{
		Posts:      len(segs),
		NoDividers: !platforms.HasThreadBreaks(body),
		Limit:      limit,
		MaxPosts:   platforms.GlobalLimits().MaxThreadSegments,
	}
	if limit > 0 {
		for i, s := range segs {
			if platforms.VisibleLen(s.Content) > limit {
				r.Over = append(r.Over, i+1)
			}
		}
	}
	r.Publishable = publishable(platforms.SplitThread(body, limit), limit, r.MaxPosts)
	return r
}

// Better reports whether a body with report r should replace one with
// report than: a publishable body beats one that isn't, and between two
// alike the one with fewer problems wins, then the one with fewer posts over
// the limit.
func (r Report) Better(than Report) bool {
	if r.Publishable != than.Publishable {
		return r.Publishable
	}
	if a, b := len(r.Problems()), len(than.Problems()); a != b {
		return a < b
	}
	return len(r.Over) < len(than.Over)
}

// publishable reports whether the saved posts pass the thread checks: two
// up to maxPosts of them, each within limit.
func publishable(segs models.ThreadSegments, limit, maxPosts int) bool {
	if len(segs) < 2 || maxPosts > 0 && len(segs) > maxPosts {
		return false
	}
	for _, s := range segs {
		if limit > 0 && platforms.VisibleLen(s.Content) > limit {
			return false
		}
	}
	return true
}

// OK reports whether the body reads as a thread that needs no length split.
func (r Report) OK() bool { return len(r.Problems()) == 0 }

// Problems lists what is wrong with the body, in words a writer can act on.
func (r Report) Problems() []string {
	var out []string
	if r.NoDividers {
		out = append(out, fmt.Sprintf("it has no %s lines between posts, so it is one long post", Divider))
	} else if r.Posts < 2 {
		out = append(out, "it is a single post, not a thread")
	}
	if r.MaxPosts > 0 && r.Posts > r.MaxPosts {
		out = append(out, fmt.Sprintf("it has %d posts; a thread takes at most %d", r.Posts, r.MaxPosts))
	}
	if len(r.Over) > 0 {
		nums := make([]string, len(r.Over))
		for i, n := range r.Over {
			nums[i] = strconv.Itoa(n)
		}
		out = append(out, fmt.Sprintf("post %s is longer than %d characters", strings.Join(nums, ", "), r.Limit))
	}
	return out
}

// RepairSystem is the system prompt for rewriting a body that failed Check
// into a thread.
func RepairSystem(platformName string, limit int) string {
	return "You fix the breaks in a social-media thread. Keep its language, voice, facts and wording; only move or add the breaks between posts, and tighten or split a post that is too long.\n\n" +
		Rules(platformName, limit) +
		"\n\nReply with the fixed thread body only: no JSON, no title, no commentary."
}

// RepairPrompt is the user prompt that hands a body and its problems to the
// writer.
func RepairPrompt(body string, r Report) string {
	return "Fix this thread: " + strings.Join(r.Problems(), "; ") + ".\n\n<thread>\n" + body + "\n</thread>"
}

// RepairReply is the thread body in a reply to RepairPrompt, without the
// <thread> tags a writer may echo back.
func RepairReply(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "<thread>")
	text = strings.TrimSuffix(text, "</thread>")
	return strings.TrimSpace(text)
}
