package post_assistant

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/analytics"
	"github.com/ogen-app/ogen/src/usecase/settings"
)

// buildPieceContext is the post's section on the message it is part of: the
// original and its adaptations, each with its platform, account, status,
// date and whether it is behind the original. Empty for a post in no set. It
// is kept out of the cached context: the other posts change on their own.
func buildPieceContext(ctx context.Context, post *models.Post, repos PostAssistantRepos, platforms []models.Platform) string {
	pc := post.Piece
	if pc == nil || len(pc.Members) == 0 {
		return ""
	}
	loc, tzName := settings.WorkspaceTimezone(ctx, repos.Settings)
	accounts := accountNames(ctx, repos, pc.Members)
	onPlatforms := map[string]bool{}
	for _, m := range pc.Members {
		onPlatforms[m.PlatformID] = true
	}

	var b strings.Builder
	fmt.Fprintf(&b, "## On %s\n", countOf(len(onPlatforms), "platform", "platforms"))
	adaptations := countOf(len(pc.Members)-1, "adaptation", "adaptations")
	if pc.IsOriginal {
		fmt.Fprintf(&b, "This post is the original, with %s written from it for other platforms or accounts.\n", adaptations)
	} else {
		fmt.Fprintf(&b, "This post is an adaptation of the original (%s); the original has %s, this post included.\n", pc.OriginalPostID, adaptations)
	}
	fmt.Fprintf(&b, "%s, dates in %s:\n", countOf(len(pc.Members), "post", "posts"), tzName)
	for _, m := range pc.Members {
		fmt.Fprintf(&b, "- %s: %s, %s, %s, ", m.PostID, platformName(platforms, m.PlatformID), cmp.Or(accounts[m.SocialAccountID], "no account"), m.Status)
		if m.ScheduledAt != nil {
			b.WriteString(m.ScheduledAt.In(loc).Format("Mon Jan 2, 15:04"))
		} else {
			b.WriteString("no date")
		}
		switch {
		case m.PostID == pc.OriginalPostID:
			b.WriteString(", original")
		case m.BehindOriginal && m.OriginalChangedAt != nil:
			b.WriteString(", behind the original (changed " + m.OriginalChangedAt.In(loc).Format("Mon Jan 2") + ")")
		case m.BehindOriginal:
			b.WriteString(", behind the original")
		}
		if m.PostID == post.ID {
			b.WriteString(" (this post)")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// accountNames names each member's account, by id: its display name, else
// its handle. Best effort: an account it can't read goes unnamed.
func accountNames(ctx context.Context, repos PostAssistantRepos, members []models.PieceMember) map[string]string {
	out := map[string]string{}
	if repos.Accounts == nil {
		return out
	}
	var ids []string
	for _, m := range members {
		if m.SocialAccountID != "" {
			ids = append(ids, m.SocialAccountID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	accounts, err := repos.Accounts.ListByIDs(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "read the accounts of the post's set failed", logging.AttrComponent, logComponent, logging.AttrError, err)
		return out
	}
	for _, a := range accounts {
		out[a.ID] = accountName(a)
	}
	return out
}

// accountName is how an account is named to the user.
func accountName(a models.SocialAccount) string {
	if a.DisplayName != "" {
		return a.DisplayName
	}
	if a.Username != "" {
		return "@" + strings.TrimPrefix(a.Username, "@")
	}
	return ""
}

// platformName is platform id's name, or the id when it is unknown.
func platformName(platforms []models.Platform, id string) string {
	for _, p := range platforms {
		if p.ID == id {
			return p.Name
		}
	}
	return cmp.Or(id, "no platform")
}

// countOf is n with its noun.
func countOf(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// digest is a text's fingerprint, to tell later whether it changed.
func digest(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// toolGetPieceStats is the open post's figures on every platform its message
// went out on, or its own alone when it is in no set, with the posts not out
// yet.
func toolGetPieceStats(ctx context.Context, _ struct{}) (*PieceStatsPayload, error) {
	st := getRequestState(ctx)
	if st.pieceStats == nil {
		return nil, assistantkit.Refused("figures aren't available here")
	}
	post, err := st.repos.Posts.GetByID(ctx, st.postID)
	if err != nil {
		return nil, writeErr(err, "load post")
	}
	out := &PieceStatsPayload{NotOut: []NotOutPost{}}
	if pc := post.Piece; pc != nil {
		out.PieceID = new(pc.ID)
		for _, m := range pc.Members {
			if m.Status != models.PostStatusPublished {
				out.NotOut = append(out.NotOut, NotOutPost{PostID: m.PostID, PlatformID: m.PlatformID, Status: string(m.Status)})
			}
		}
		out.Data, out.Reason, err = st.pieceStats.PieceStats(ctx, pc.ID)
	} else {
		if post.Status != models.PostStatusPublished {
			out.NotOut = append(out.NotOut, NotOutPost{PostID: post.ID, PlatformID: post.PlatformID, Status: string(post.Status)})
		}
		out.Data, out.Reason, err = st.pieceStats.PostAsPieceStats(ctx, post.ID)
	}
	if errors.Is(err, analytics.ErrPieceNotFound) || errors.Is(err, analytics.ErrPostNotFound) {
		return nil, assistantkit.Refused("the post's adaptations changed while I read them; ask again")
	}
	if err != nil {
		return nil, fmt.Errorf("read the figures: %w", err)
	}
	st.pieceStatsResult = out
	return out, nil
}
