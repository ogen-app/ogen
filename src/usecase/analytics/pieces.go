package analytics

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/analytics/insights"
	"github.com/ogen-app/ogen/src/analytics/performers"
	"github.com/ogen-app/ogen/src/analytics/pieces"
	"github.com/ogen-app/ogen/src/analytics/timeframe"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// ErrPieceNotFound is a set that is unknown or another tenant's.
var ErrPieceNotFound = errors.New("set not found")

// Performers groups.
const (
	GroupPost    = "post"
	GroupMessage = "message"
)

// PieceStatsResult is a message across platforms: each published member side
// by side, their summed counts and the member that did best.
type PieceStatsResult struct {
	// PieceID is null for a post in no set.
	PieceID    *string          `json:"piece_id"`
	Posts      []pieces.PostRow `json:"posts"`
	Totals     pieces.Totals    `json:"totals"`
	BestPostID *string          `json:"best_post_id"`
	UpdatedAt  time.Time        `json:"updated_at"`
}

// PieceStats measures set pieceID across its published members. A set
// with no published member reports ReasonNoData; an unknown one is
// ErrPieceNotFound.
func (s *Service) PieceStats(ctx context.Context, pieceID string) (*PieceStatsResult, string, error) {
	if s.Repo == nil {
		return nil, ReasonNotConfigured, nil
	}
	if s.Pieces == nil || s.Posts == nil {
		return nil, "", ErrPieceNotFound
	}
	if _, err := s.Pieces.GetByID(ctx, pieceID); errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrPieceNotFound
	} else if err != nil {
		return nil, "", err
	}
	posts, err := s.Posts.PublishedPieceMembers(ctx, []string{pieceID})
	if err != nil {
		return nil, "", err
	}
	return s.pieceStats(ctx, posts, &pieceID)
}

// PostAsPieceStats is PieceStats for post postID: its set's when it is in
// one, else the post alone as a message of one. ErrPostNotFound for an
// unknown post.
func (s *Service) PostAsPieceStats(ctx context.Context, postID string) (*PieceStatsResult, string, error) {
	if s.Repo == nil {
		return nil, ReasonNotConfigured, nil
	}
	if s.Posts == nil {
		return nil, "", ErrPostNotFound
	}
	post, err := s.Posts.GetRowByID(ctx, postID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrPostNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if post.PieceID != nil {
		return s.PieceStats(ctx, *post.PieceID)
	}
	if post.Status != models.PostStatusPublished {
		return nil, ReasonNoData, nil
	}
	return s.pieceStats(ctx, []repository.PieceMemberPost{{
		ID: post.ID, CampaignID: post.CampaignID, PlatformID: post.PlatformID, SocialAccountID: post.SocialAccountID,
		Title: post.Title, PublishedAt: post.PublishedAt, PublisherPostID: post.PublisherPostID, OriginalPostID: post.ID,
	}}, nil)
}

func (s *Service) pieceStats(ctx context.Context, posts []repository.PieceMemberPost, pieceID *string) (*PieceStatsResult, string, error) {
	if len(posts) == 0 {
		return nil, ReasonNoData, nil
	}
	members, err := s.members(ctx, posts)
	if err != nil {
		return nil, "", err
	}
	res := &PieceStatsResult{PieceID: pieceID, Posts: make([]pieces.PostRow, len(members)), Totals: pieces.Sum(members), UpdatedAt: pieces.UpdatedAt(members)}
	for i, m := range members {
		res.Posts[i] = pieces.Row(m)
	}
	if best := pieces.Best(members); best != nil {
		res.BestPostID = new(best.PostID)
	}
	return res, "", nil
}

// members turns published posts into members with their figures, read in
// one query, and their scores against their platform's usual
// (engagement-rate basis).
func (s *Service) members(ctx context.Context, posts []repository.PieceMemberPost) ([]pieces.Member, error) {
	platforms, err := s.platformsByID(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(posts))
	for i, p := range posts {
		ids[i] = p.ID
	}
	rows := make(map[string]models.PostAnalytics, len(posts))
	read, err := s.Repo.ListByPostIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range read {
		rows[r.PostID] = r
	}
	out := make([]pieces.Member, len(posts))
	for i, p := range posts {
		plat := platforms[p.PlatformID]
		m := pieces.Member{
			PostID: p.ID, PieceID: p.PieceID, CampaignID: p.CampaignID, PlatformID: p.PlatformID, PlatformSlug: plat.ZernioID,
			SocialAccountID: p.SocialAccountID, Title: p.Title, IsOriginal: p.OriginalPostID == p.ID,
			Tracked: plat.AnalyticsSupported && p.PublisherPostID != "",
		}
		if p.PublishedAt != nil {
			m.PublishedAt = *p.PublishedAt
		}
		if r, ok := rows[p.ID]; ok {
			m.Metrics = metricsOf(r)
			m.Account.ID, m.Account.Username = AccountRef(&r)
			// A row that names no account is the post's own social account's.
			m.Account.ID = cmp.Or(m.Account.ID, p.SocialAccountID)
		}
		out[i] = m
	}
	return out, s.score(ctx, out, rows)
}

// score sets each member with figures against its platform's usual, on the
// engagement-rate basis, as /performers?by=engagement_rate shows it.
func (s *Service) score(ctx context.Context, members []pieces.Member, rows map[string]models.PostAnalytics) error {
	var cands []performers.Candidate
	var at []int
	now := time.Now().UTC()
	for i, m := range members {
		r, ok := rows[m.PostID]
		if !ok || r.PublishedAt == nil {
			continue
		}
		cands = append(cands, performers.Candidate{
			PostID: r.PostID, Platform: r.Platform, Reach: r.Reach, Impressions: r.Impressions,
			Likes: r.Likes, Comments: r.Comments, Shares: r.Shares, EngagementRate: r.EngagementRate,
			PublishedAt: *r.PublishedAt, AgeDays: daysBetween(*r.PublishedAt, now),
		})
		at = append(at, i)
	}
	if len(cands) == 0 {
		return nil
	}
	samples, err := s.reachSamples(ctx)
	if err != nil {
		return err
	}
	for k, row := range performers.Score(cands, toPerfSamples(samples), performers.ByEngagementRate) {
		m := &members[at[k]]
		m.AgainstTypical, m.Baseline, m.ReachStillAccruing = row.Multiple(), row.Baseline, row.ReachStillAccruing
	}
	return nil
}

func metricsOf(r models.PostAnalytics) *pieces.Metrics {
	return &pieces.Metrics{
		Impressions: r.Impressions, Reach: r.Reach, Views: r.Views, Likes: r.Likes, Comments: r.Comments,
		Shares: r.Shares, Clicks: r.Clicks, EngagementRate: r.EngagementRate, LastCheckedAt: r.LastCheckedAt,
	}
}

// platformsByID indexes every platform by id.
func (s *Service) platformsByID(ctx context.Context) (map[string]models.Platform, error) {
	out := map[string]models.Platform{}
	if s.Platforms == nil {
		return out, nil
	}
	plats, err := s.Platforms.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range plats {
		out[p.ID] = p
	}
	return out, nil
}

// messagesOf groups members into messages: a set's by its id, dated by its
// original, or by its earliest member when the original isn't published.
func messagesOf(members []pieces.Member, posts []repository.PieceMemberPost) []pieces.Message {
	byPiece := map[string]*pieces.Message{}
	var order []string
	var out []pieces.Message
	for i, m := range members {
		p := posts[i]
		if m.PieceID == "" {
			out = append(out, pieces.Message{PostID: m.PostID, CampaignID: m.CampaignID, Title: m.Title, Date: m.PublishedAt, Members: []pieces.Member{m}})
			continue
		}
		msg, ok := byPiece[m.PieceID]
		if !ok {
			msg = &pieces.Message{PieceID: m.PieceID, PostID: p.OriginalPostID, CampaignID: m.CampaignID, Title: p.OriginalTitle}
			if p.OriginalPublishedAt != nil {
				msg.Date = *p.OriginalPublishedAt
			}
			byPiece[m.PieceID] = msg
			order = append(order, m.PieceID)
		}
		msg.Members = append(msg.Members, m)
	}
	for _, id := range order {
		msg := byPiece[id]
		if msg.Date.IsZero() {
			for _, m := range msg.Members {
				if msg.Date.IsZero() || m.PublishedAt.Before(msg.Date) {
					msg.Date = m.PublishedAt
				}
			}
		}
		out = append(out, *msg)
	}
	return out
}

// inWindow reports whether t is in [rng.From, rng.To).
func inWindow(t time.Time, rng timeframe.Range) bool {
	return !t.Before(rng.From) && t.Before(rng.To)
}

// windowMessages are the messages dated in rng: the sets of the posts
// published in rng, with every published member, and those posts in no set.
// A non-empty campaignID narrows to that campaign's posts.
func (s *Service) windowMessages(ctx context.Context, rng timeframe.Range, campaignID string) ([]pieces.Message, error) {
	if s.Posts == nil {
		return nil, nil
	}
	published, err := s.Posts.PublishedInWindow(ctx, rng.From, rng.To, campaignID)
	if err != nil {
		return nil, err
	}
	var pieceIDs []string
	var posts []repository.PieceMemberPost
	for _, p := range published {
		if p.PieceID == "" {
			p.OriginalPostID = p.ID
			posts = append(posts, p)
		} else if !slices.Contains(pieceIDs, p.PieceID) {
			pieceIDs = append(pieceIDs, p.PieceID)
		}
	}
	set, err := s.Posts.PublishedPieceMembers(ctx, pieceIDs)
	if err != nil {
		return nil, err
	}
	posts = append(posts, set...)
	members, err := s.members(ctx, posts)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(messagesOf(members, posts), func(m pieces.Message) bool { return !inWindow(m.Date, rng) }), nil
}

// updatedAt is when the figures of msgs' members were last checked.
func updatedAt(msgs []pieces.Message) time.Time {
	var at time.Time
	for _, msg := range msgs {
		if t := pieces.UpdatedAt(msg.Members); t.After(at) {
			at = t
		}
	}
	return at
}

// measured reports whether a member of msg has figures.
func measured(msg pieces.Message) bool {
	return slices.ContainsFunc(msg.Members, func(m pieces.Member) bool { return m.Metrics != nil })
}

// MessagePerformersResult is the board by message: a set is one row, ranked
// on its summed interactions.
type MessagePerformersResult struct {
	Window        Window              `json:"window"`
	UpdatedAt     time.Time           `json:"updated_at"`
	By            string              `json:"by"`
	Group         string              `json:"group"`
	TotalPosts    int                 `json:"total_posts"`
	TotalMessages int                 `json:"total_messages"`
	Best          []pieces.MessageRow `json:"best"`
	Worst         []pieces.MessageRow `json:"worst"`
	Insights      []insights.Insight  `json:"insights"`
}

// PerformersByMessage ranks the window's messages on their summed
// interactions: a set's published members (those published after the window
// too), dated by its original, and each post in no set as a message of one.
// A campaign scope keeps or drops whole messages; a platform scope keeps the
// messages with a member on its platforms and counts only those members. A
// message none of whose counted members has figures is left out.
func (s *Service) PerformersByMessage(ctx context.Context, rng timeframe.Range, sc *Scope, limit int) (*MessagePerformersResult, string, error) {
	if s.Repo == nil {
		return nil, ReasonNotConfigured, nil
	}
	msgs, err := s.windowMessages(ctx, rng, "")
	if err != nil {
		return nil, "", err
	}
	kept := msgs[:0:0]
	for _, msg := range msgs {
		if !sc.AllowsCampaign(msg.CampaignID) {
			continue
		}
		if msg, ok := pieces.KeepMembers(msg, func(m pieces.Member) bool { return sc.AllowsPlatformID(m.PlatformID) }); ok && measured(msg) {
			kept = append(kept, msg)
		}
	}
	if len(kept) == 0 {
		return nil, ReasonNoData, nil
	}
	s.labelLoneMembers(ctx, kept)
	b := pieces.BuildMessages(kept, limit)
	return &MessagePerformersResult{
		Window: Window{From: rng.FromISO(), To: rng.ToISO(), Days: rng.Days}, UpdatedAt: updatedAt(kept),
		By: performers.ByInteractions, Group: GroupMessage, TotalPosts: b.TotalPosts, TotalMessages: b.TotalMessages,
		Best: b.Best, Worst: b.Worst, Insights: []insights.Insight{},
	}, "", nil
}

// labelLoneMembers labels the account of each message of one member as the
// board by post does, since its row shows that post's account.
func (s *Service) labelLoneMembers(ctx context.Context, msgs []pieces.Message) {
	var ids []string
	for _, msg := range msgs {
		if len(msg.Members) == 1 {
			if id := msg.Members[0].Account.ID; id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	known := s.LoadAccounts(ctx, ids)
	for _, msg := range msgs {
		if len(msg.Members) == 1 {
			a := &msg.Members[0].Account
			l := LabelAccount(a.ID, a.Username, known)
			*a = performers.Account{ID: l.ID, Username: l.Username, DisplayName: l.DisplayName, AvatarURL: l.AvatarURL}
		}
	}
}

// MessagesResult is a campaign's message × platform grid.
type MessagesResult struct {
	Window    Window           `json:"window"`
	UpdatedAt time.Time        `json:"updated_at"`
	Platforms []string         `json:"platforms"`
	Rows      []pieces.GridRow `json:"rows"`
}

// Messages lays out campaignID's messages dated in rng against every
// platform one of them went out on, each cell the member there scored
// against its platform's usual. ErrCampaignNotFound for an unknown campaign.
func (s *Service) Messages(ctx context.Context, rng timeframe.Range, campaignID string) (*MessagesResult, string, error) {
	if s.Repo == nil {
		return nil, ReasonNotConfigured, nil
	}
	if s.Campaigns == nil || s.Posts == nil {
		return nil, "", ErrCampaignNotFound
	}
	if _, err := s.Campaigns.GetByID(ctx, campaignID); errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrCampaignNotFound
	} else if err != nil {
		return nil, "", err
	}
	msgs, err := s.windowMessages(ctx, rng, campaignID)
	if err != nil {
		return nil, "", err
	}
	if len(msgs) == 0 {
		return nil, ReasonNoData, nil
	}
	order, err := s.platformOrder(ctx)
	if err != nil {
		return nil, "", err
	}
	g := pieces.BuildGrid(msgs, order)
	return &MessagesResult{
		Window: Window{From: rng.FromISO(), To: rng.ToISO(), Days: rng.Days}, UpdatedAt: updatedAt(msgs),
		Platforms: g.Platforms, Rows: g.Rows,
	}, "", nil
}

// platformOrder is every platform id in sort order.
func (s *Service) platformOrder(ctx context.Context) ([]string, error) {
	if s.Platforms == nil {
		return nil, nil
	}
	plats, err := s.Platforms.List(ctx)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(plats, func(a, b models.Platform) int { return a.SortOrder - b.SortOrder })
	ids := make([]string, len(plats))
	for i, p := range plats {
		ids[i] = p.ID
	}
	return ids, nil
}
