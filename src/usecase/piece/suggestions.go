package piece

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/kernel/textgist"
	"github.com/ogen-app/ogen/src/kernel/textmatch"
)

// Why a post looks like the same message.
const (
	ReasonSameIdea       = "same_idea"
	ReasonSameTitle      = "same_title"
	ReasonSimilarTitle   = "similar_title"
	ReasonSimilarOpening = "similar_opening"
)

// reasonWeight ranks suggestions: a shared idea says most.
var reasonWeight = map[string]int{ReasonSameIdea: 4, ReasonSameTitle: 3, ReasonSimilarTitle: 2, ReasonSimilarOpening: 1}

const (
	// maxSuggestions caps the posts suggested.
	maxSuggestions = 10
	// maxSuggestionScan caps the posts compared, newest first.
	maxSuggestionScan = 500
	// Similarity thresholds (Jaccard index of the words) and the fewest
	// words each side needs for one to count.
	similarTitle      = 0.6
	similarTitleWords = 2
	similarOpening    = 0.5
	similarOpenWords  = 4
	// maxOpeningRunes caps the first sentence compared.
	maxOpeningRunes = 200
)

// Suggestion is a post that looks like the same message as the one asked
// about.
type Suggestion struct {
	PostID  string
	Reasons []string
	// InOtherPiece reports that the post is an adaptation in another set, so
	// it can't be linked until it is unlinked there.
	InOtherPiece bool
}

// candidate is a post compared, with what the comparison reads.
type candidate struct {
	ID             string                `bun:"id"`
	Title          string                `bun:"title"`
	Content        string                `bun:"content"`
	ThreadSegments models.ThreadSegments `bun:"thread_segments"`
	PieceID        *string               `bun:"piece_id"`
	ScheduledAt    *time.Time            `bun:"scheduled_at"`
	CreatedAt      time.Time             `bun:"created_at"`
}

// Suggestions returns up to 10 posts of postID's campaign that look like the
// same message, outside its own set: they share an idea, a title or a close
// title, or open alike. Best first; deterministic, with no model call.
func (s *Service) Suggestions(ctx context.Context, postID string) ([]Suggestion, error) {
	post, err := s.posts.GetRowByID(ctx, postID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPostNotFound
	}
	if err != nil {
		return nil, err
	}
	var candidates []candidate
	q := s.db.NewSelect().Model((*models.Post)(nil)).
		Column("po.id", "po.title", "po.content", "po.thread_segments", "po.piece_id", "po.scheduled_at", "po.created_at").
		Where("po.campaign_id = ?", post.CampaignID).
		Where("po.id <> ?", post.ID).
		OrderExpr("po.created_at DESC, po.id DESC").
		Limit(maxSuggestionScan)
	if post.PieceID != nil {
		q = q.Where("po.piece_id IS DISTINCT FROM ?", *post.PieceID)
	}
	if err := q.Scan(ctx, &candidates); err != nil {
		return nil, fmt.Errorf("read the campaign's posts: %w", err)
	}
	if len(candidates) == 0 {
		return []Suggestion{}, nil
	}
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID
	}
	sharedIdea, err := s.sharedIdeaPosts(ctx, post.ID, ids)
	if err != nil {
		return nil, err
	}
	suffixes, err := s.platformSuffixes(ctx)
	if err != nil {
		return nil, err
	}

	me := candidate{ID: post.ID, Title: post.Title, Content: post.Content, ThreadSegments: post.ThreadSegments}
	mine := newGist(me, suffixes)
	type scored struct {
		candidate
		Suggestion
		weight int
	}
	var out []scored
	for _, c := range candidates {
		reasons := reasonsFor(mine, newGist(c, suffixes), sharedIdea[c.ID])
		if len(reasons) == 0 {
			continue
		}
		weight := 0
		for _, r := range reasons {
			weight += reasonWeight[r]
		}
		out = append(out, scored{
			candidate:  c,
			Suggestion: Suggestion{PostID: c.ID, Reasons: reasons, InOtherPiece: c.PieceID != nil},
			weight:     weight,
		})
	}
	slices.SortFunc(out, func(a, b scored) int {
		return cmp.Or(
			cmp.Compare(b.weight, a.weight),
			compareBool(a.InOtherPiece, b.InOtherPiece),
			compareDistance(a.ScheduledAt, b.ScheduledAt, post.ScheduledAt),
			b.CreatedAt.Compare(a.CreatedAt),
			cmp.Compare(a.ID, b.ID),
		)
	})
	suggestions := make([]Suggestion, 0, min(len(out), maxSuggestions))
	for _, sc := range out[:min(len(out), maxSuggestions)] {
		suggestions = append(suggestions, sc.Suggestion)
	}
	return suggestions, nil
}

// compareBool puts false before true.
func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	}
	return 1
}

// compareDistance puts the date closer to anchor first, undated last.
func compareDistance(a, b, anchor *time.Time) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	case anchor == nil:
		return 0
	}
	return cmp.Compare(a.Sub(*anchor).Abs(), b.Sub(*anchor).Abs())
}

// gist is what a post is compared by.
type gist struct {
	title        string
	titleWords   []string
	openingWords []string
}

func newGist(c candidate, suffixes []string) gist {
	g := gist{title: normalizeTitle(c.Title, suffixes)}
	g.titleWords = textmatch.Tokenize(g.title)
	g.openingWords = textmatch.Tokenize(opening(c))
	return g
}

// reasonsFor is why b looks like the same message as a, strongest first.
func reasonsFor(a, b gist, sameIdea bool) []string {
	var reasons []string
	if sameIdea {
		reasons = append(reasons, ReasonSameIdea)
	}
	switch {
	case a.title != "" && a.title == b.title:
		reasons = append(reasons, ReasonSameTitle)
	case len(a.titleWords) >= similarTitleWords && len(b.titleWords) >= similarTitleWords &&
		textmatch.Jaccard(a.titleWords, b.titleWords) >= similarTitle:
		reasons = append(reasons, ReasonSimilarTitle)
	}
	if len(a.openingWords) >= similarOpenWords && len(b.openingWords) >= similarOpenWords &&
		textmatch.Jaccard(a.openingWords, b.openingWords) >= similarOpening {
		reasons = append(reasons, ReasonSimilarOpening)
	}
	return reasons
}

// normalizeTitle lowercases a title, strips its Markdown, the " (<platform>)"
// an unlinked copy for another platform is given, and extra spaces.
func normalizeTitle(title string, suffixes []string) string {
	t := strings.ToLower(textgist.Plain(title))
	for _, suffix := range suffixes {
		if cut, ok := strings.CutSuffix(t, suffix); ok {
			t = cut
			break
		}
	}
	return strings.Join(strings.Fields(t), " ")
}

// opening is the post's first sentence: of its first thread post for a
// thread, cut at the first line break, '.', '!' or '?', at most 200 runes.
func opening(c candidate) string {
	body := c.Content
	if len(c.ThreadSegments) > 0 {
		body = c.ThreadSegments.RootContent()
	}
	for line := range strings.Lines(body) {
		if line = strings.TrimSpace(line); line != "" {
			body = line
			break
		}
	}
	text := textgist.Plain(body)
	if i := strings.IndexAny(text, ".!?"); i >= 0 {
		text = text[:i]
	}
	if utf8.RuneCountInString(text) > maxOpeningRunes {
		text = string([]rune(text)[:maxOpeningRunes])
	}
	return text
}

// sharedIdeaPosts reports which of candidateIDs share an idea with postID.
func (s *Service) sharedIdeaPosts(ctx context.Context, postID string, candidateIDs []string) (map[string]bool, error) {
	var ids []string
	err := s.db.NewSelect().Model((*models.PostIdea)(nil)).
		ColumnExpr("DISTINCT other.post_id").
		Join("JOIN post_ideas AS other ON other.idea_id = pi.idea_id AND other.tenant_id = pi.tenant_id").
		Where("pi.post_id = ?", postID).
		Where("other.post_id IN (?)", bun.List(candidateIDs)).
		Scan(ctx, &ids)
	if err != nil {
		return nil, fmt.Errorf("read the posts' shared ideas: %w", err)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// platformSuffixes are the " (<platform>)" endings an unlinked copy's title
// is given, lowercased.
func (s *Service) platformSuffixes(ctx context.Context) ([]string, error) {
	var names []string
	if err := s.db.NewSelect().Model((*models.Platform)(nil)).Column("name").Scan(ctx, &names); err != nil {
		return nil, fmt.Errorf("read the platforms' names: %w", err)
	}
	suffixes := make([]string, len(names))
	for i, n := range names {
		suffixes[i] = " (" + strings.ToLower(n) + ")"
	}
	return suffixes, nil
}
