package analytics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/analytics/timeframe"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// calls counts the fake reads, each one query.
type calls map[string]int

type setAnalytics struct {
	repository.PostAnalyticsRepository
	rows  map[string]models.PostAnalytics
	calls calls
}

func (r setAnalytics) ListByPostIDs(_ context.Context, ids []string) ([]models.PostAnalytics, error) {
	r.calls["analytics.ListByPostIDs"]++
	var out []models.PostAnalytics
	for _, id := range ids {
		if row, ok := r.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r setAnalytics) ReachByAgeSamples(context.Context) ([]repository.ReachAgeSample, error) {
	r.calls["analytics.ReachByAgeSamples"]++
	return nil, nil
}

// setPosts is the OLTP side: posts with their set.
type setPosts struct {
	repository.PostRepository
	posts    []models.Post
	original map[string]string // piece → original post
	calls    calls
}

func (r setPosts) find(id string) *models.Post {
	for i := range r.posts {
		if r.posts[i].ID == id {
			return &r.posts[i]
		}
	}
	return nil
}

func (r setPosts) member(p models.Post) repository.PieceMemberPost {
	m := repository.PieceMemberPost{ID: p.ID, CampaignID: p.CampaignID, PlatformID: p.PlatformID, SocialAccountID: p.SocialAccountID,
		Title: p.Title, PublishedAt: p.PublishedAt, PublisherPostID: p.PublisherPostID}
	if p.PieceID != nil {
		m.PieceID = *p.PieceID
		o := r.find(r.original[*p.PieceID])
		m.OriginalPostID, m.OriginalTitle, m.OriginalPublishedAt = o.ID, o.Title, o.PublishedAt
	}
	return m
}

func (r setPosts) PublishedPieceMembers(_ context.Context, pieceIDs []string) ([]repository.PieceMemberPost, error) {
	r.calls["posts.PublishedPieceMembers"]++
	var out []repository.PieceMemberPost
	for _, p := range r.posts {
		if p.PieceID != nil && slices.Contains(pieceIDs, *p.PieceID) && p.Status == models.PostStatusPublished {
			out = append(out, r.member(p))
		}
	}
	return out, nil
}

func (r setPosts) PublishedInWindow(_ context.Context, from, to time.Time, campaignID string) ([]repository.PieceMemberPost, error) {
	r.calls["posts.PublishedInWindow"]++
	var out []repository.PieceMemberPost
	for _, p := range r.posts {
		if (campaignID == "" || p.CampaignID == campaignID) && p.Status == models.PostStatusPublished && !p.PublishedAt.Before(from) && p.PublishedAt.Before(to) {
			out = append(out, r.member(p))
		}
	}
	return out, nil
}

func (r setPosts) GetRowByID(_ context.Context, id string) (*models.Post, error) {
	if p := r.find(id); p != nil {
		return p, nil
	}
	return nil, sql.ErrNoRows
}

type setPieces struct {
	repository.PieceRepository
	ids []string
}

func (r setPieces) GetByID(_ context.Context, id string) (*models.ContentPiece, error) {
	if slices.Contains(r.ids, id) {
		return &models.ContentPiece{ID: id}, nil
	}
	return nil, sql.ErrNoRows
}

type setPlatforms struct {
	repository.PlatformRepository
	calls calls
}

func (r setPlatforms) List(context.Context) ([]models.Platform, error) {
	r.calls["platforms.List"]++
	return []models.Platform{
		{ID: "li", Name: "LinkedIn", ZernioID: "linkedin", AnalyticsSupported: true, SortOrder: 20},
		{ID: "x", Name: "X", ZernioID: "twitter", AnalyticsSupported: true, SortOrder: 10},
		{ID: "tg", Name: "Telegram", ZernioID: "telegram", AnalyticsSupported: false, SortOrder: 70},
		{ID: "th", Name: "Threads", ZernioID: "threads", AnalyticsSupported: true, SortOrder: 60},
	}, nil
}

type setCampaigns struct{ repository.CampaignRepository }

func (setCampaigns) GetByID(_ context.Context, id string) (*models.Campaign, error) {
	if id == "c1" || id == "c2" {
		return &models.Campaign{ID: id, Name: id}, nil
	}
	return nil, sql.ErrNoRows
}

type setFixture struct {
	svc   *Service
	posts *setPosts
	rows  map[string]models.PostAnalytics
	calls calls
}

func newSetFixture() *setFixture {
	c := calls{}
	posts := &setPosts{original: map[string]string{}, calls: c}
	rows := map[string]models.PostAnalytics{}
	return &setFixture{
		posts: posts, rows: rows, calls: c,
		svc: &Service{
			Repo: setAnalytics{rows: rows, calls: c}, Posts: posts, Platforms: setPlatforms{calls: c},
			Campaigns: setCampaigns{}, Pieces: setPieces{ids: []string{"s1", "s2", "empty"}},
		},
	}
}

func dec(day int) *time.Time { return new(time.Date(2026, 12, day, 9, 0, 0, 0, time.UTC)) }

// post adds an OLTP post; with metrics it gets an analytics row.
func (f *setFixture) post(id, piece, campaign, platform string, status models.PostStatus, published *time.Time, publisher string, likes int) {
	p := models.Post{ID: id, CampaignID: campaign, PlatformID: platform, Title: "Title " + id, Status: status, PublishedAt: published, PublisherPostID: publisher}
	if piece != "" {
		p.PieceID = new(piece)
		if _, ok := f.posts.original[piece]; !ok {
			f.posts.original[piece] = id
		}
	}
	f.posts.posts = append(f.posts.posts, p)
	if likes >= 0 && published != nil {
		f.rows[id] = models.PostAnalytics{PostID: id, Platform: platform, Title: "Row " + id, PublishedAt: published,
			Reach: 100, Impressions: 300, Likes: likes, Comments: 1, Shares: 1, Clicks: 2, EngagementRate: float64(likes+2) / 100,
			LastCheckedAt: published.Add(time.Hour)}
	}
}

func TestPieceStats(t *testing.T) {
	f := newSetFixture()
	pub := models.PostStatusPublished
	f.post("o", "s1", "c1", "li", pub, dec(1), "z-o", 10)
	f.post("x", "s1", "c1", "x", pub, dec(2), "z-x", 30)
	f.post("waiting", "s1", "c1", "th", pub, dec(3), "z-w", -1)
	f.post("tg", "s1", "c1", "tg", pub, dec(3), "z-tg", -1)
	f.post("draft", "s1", "c1", "th", models.PostStatusDraft, nil, "", -1)

	res, reason, err := f.svc.PieceStats(context.Background(), "s1")
	if err != nil || reason != "" {
		t.Fatalf("PieceStats = %v, %q", err, reason)
	}
	if len(res.Posts) != 4 {
		t.Fatalf("posts = %d, want the 4 published", len(res.Posts))
	}
	states := map[string]string{}
	for _, p := range res.Posts {
		states[p.PostID] = p.MetricsState
	}
	if states["o"] != "ready" || states["waiting"] != "awaiting_platform" || states["tg"] != "not_tracked" {
		t.Errorf("states = %v", states)
	}
	if !res.Posts[0].IsOriginal || res.Posts[0].SeenBy.Metric != "impressions" {
		t.Errorf("original row = %+v", res.Posts[0])
	}
	if res.Totals.Reactions != 40 || res.Totals.Engagements != 44 || res.Totals.LinkClicks != 4 || res.Totals.Interactions != 48 {
		t.Errorf("totals = %+v", res.Totals)
	}
	// No baseline for either: the most engagements wins.
	if res.BestPostID == nil || *res.BestPostID != "x" {
		t.Errorf("best = %v", res.BestPostID)
	}
	if !res.UpdatedAt.Equal(dec(2).Add(time.Hour)) {
		t.Errorf("updated_at = %v", res.UpdatedAt)
	}

	if _, _, err := f.svc.PieceStats(context.Background(), "nope"); !errors.Is(err, ErrPieceNotFound) {
		t.Errorf("unknown set = %v", err)
	}
	if _, reason, _ := f.svc.PieceStats(context.Background(), "empty"); reason != ReasonNoData {
		t.Errorf("no published member = %q", reason)
	}
	if _, reason, _ := (&Service{}).PieceStats(context.Background(), "s1"); reason != ReasonNotConfigured {
		t.Errorf("no analytics = %q", reason)
	}
}

func TestPostAsPieceStats(t *testing.T) {
	f := newSetFixture()
	f.post("solo", "", "c1", "li", models.PostStatusPublished, dec(1), "z", 5)
	res, _, err := f.svc.PostAsPieceStats(context.Background(), "solo")
	if err != nil || res.PieceID != nil || len(res.Posts) != 1 || !res.Posts[0].IsOriginal {
		t.Fatalf("post as a message = %+v, %v", res, err)
	}
	if _, _, err := f.svc.PostAsPieceStats(context.Background(), "nope"); !errors.Is(err, ErrPostNotFound) {
		t.Errorf("unknown post = %v", err)
	}
}

func window(from, to int) timeframe.Range {
	return timeframe.Range{From: time.Date(2026, 12, from, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, to, 0, 0, 0, 0, time.UTC), Days: to - from}
}

func TestPerformersByMessage(t *testing.T) {
	f := newSetFixture()
	pub := models.PostStatusPublished
	// s1: the original in the window, an adaptation published after it.
	f.post("o1", "s1", "c1", "li", pub, dec(5), "z", 10)
	f.post("a1", "s1", "c1", "x", pub, dec(20), "z", 30)
	// s2: an unpublished original; dated by its earliest member.
	f.post("o2", "s2", "c2", "li", models.PostStatusDraft, nil, "", -1)
	f.post("a2", "s2", "c2", "th", pub, dec(6), "z", 5)
	f.post("solo", "", "c1", "x", pub, dec(7), "z", 1)

	res, _, err := f.svc.PerformersByMessage(context.Background(), window(1, 10), nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	if res.Group != GroupMessage || res.By != "interactions" || res.TotalMessages != 3 || res.TotalPosts != 4 {
		t.Fatalf("result = %+v", res)
	}
	top := res.Best[0]
	if top.PieceID == nil || *top.PieceID != "s1" || top.Engagements != 44 || top.PostID != "o1" || top.CampaignID != "c1" {
		t.Errorf("top = %+v, want s1 with the later member summed", top)
	}
	var s2 *time.Time
	for _, r := range res.Best {
		if r.PieceID != nil && *r.PieceID == "s2" {
			s2 = &r.PublishedAt
			if r.Title != "Title o2" {
				t.Errorf("s2 title = %q, want the original's", r.Title)
			}
		}
	}
	if s2 == nil || !s2.Equal(*dec(6)) {
		t.Errorf("s2 dated %v, want its earliest member's", s2)
	}

	// Campaign c1 keeps s1 and solo; X alone sums only the X members.
	sc := &Scope{campaignID: "c1"}
	res, _, _ = f.svc.PerformersByMessage(context.Background(), window(1, 10), sc, 5)
	if res.TotalMessages != 2 {
		t.Errorf("campaign c1 = %d messages", res.TotalMessages)
	}
	sc = &Scope{ids: map[string]bool{"x": true}, slugs: map[string]bool{"twitter": true}}
	res, _, _ = f.svc.PerformersByMessage(context.Background(), window(1, 10), sc, 5)
	if res.TotalMessages != 2 || res.Best[0].Engagements != 32 || !slices.Equal(res.Best[0].Platforms, []string{"x"}) {
		t.Errorf("X only = %+v", res.Best)
	}
}

// A message is found from its published posts, not its analytics rows: an
// untracked original in the window still brings in the adaptation published
// after it, whose check dates the board.
func TestPerformersByMessageFindsUnmeasuredOriginals(t *testing.T) {
	f := newSetFixture()
	pub := models.PostStatusPublished
	f.post("tg", "s1", "c1", "tg", pub, dec(5), "", -1)
	f.post("li", "s1", "c1", "li", pub, dec(20), "z", 10)
	// Nothing measured: nothing to rank.
	f.post("quiet", "", "c1", "tg", pub, dec(6), "", -1)

	res, reason, err := f.svc.PerformersByMessage(context.Background(), window(1, 10), nil, 5)
	if err != nil || reason != "" {
		t.Fatalf("PerformersByMessage = %v, %q", err, reason)
	}
	if res.TotalMessages != 1 || res.Best[0].PostID != "tg" || res.Best[0].Engagements != 12 {
		t.Fatalf("board = %+v, want s1 dated by its Telegram original", res.Best)
	}
	if !res.UpdatedAt.Equal(dec(20).Add(time.Hour)) {
		t.Errorf("updated_at = %v, want the adaptation's check", res.UpdatedAt)
	}
	// Telegram alone counts no figures.
	sc := &Scope{ids: map[string]bool{"tg": true}, slugs: map[string]bool{"telegram": true}}
	if _, reason, _ := f.svc.PerformersByMessage(context.Background(), window(1, 10), sc, 5); reason != ReasonNoData {
		t.Errorf("Telegram only = %q, want no data", reason)
	}
}

type setAccounts struct {
	repository.SocialAccountRepository
	accounts []models.SocialAccount
}

func (r setAccounts) ListByIDs(_ context.Context, ids []string) ([]models.SocialAccount, error) {
	var out []models.SocialAccount
	for _, a := range r.accounts {
		if slices.Contains(ids, a.ID) {
			out = append(out, a)
		}
	}
	return out, nil
}

// A one-post message whose analytics row names no account is labelled from
// the post's own social account; one the row names keeps it; a post with no
// social account keeps an empty account.
func TestPerformersByMessageLabelsLoneAccounts(t *testing.T) {
	f := newSetFixture()
	pub := models.PostStatusPublished
	f.post("nameless", "", "c1", "li", pub, dec(3), "z", 30)
	f.post("named", "", "c1", "x", pub, dec(4), "z", 20)
	f.post("manual", "", "c1", "th", pub, dec(5), "z", 10)
	f.posts.posts[0].SocialAccountID = "acc_nw"
	f.posts.posts[1].SocialAccountID = "acc_post"
	named := f.rows["named"]
	named.PlatformAnalytics = models.PlatformAnalyticsList{{Platform: "x", AccountID: "acc_row", AccountUsername: "row_handle"}}
	f.rows["named"] = named
	f.svc.Accounts = setAccounts{accounts: []models.SocialAccount{
		{ID: "acc_nw", Username: "northwind", DisplayName: "Northwind", AvatarKey: "nw.png"},
		{ID: "acc_row", Username: "row_handle", DisplayName: "Row Account", AvatarKey: "row.png"},
		{ID: "acc_post", Username: "post_handle", DisplayName: "Post Account", AvatarKey: "post.png"},
	}}
	f.svc.AvatarURL = func(_ context.Context, key string) string { return "https://cdn/" + key }

	res, _, err := f.svc.PerformersByMessage(context.Background(), window(1, 10), nil, 5)
	if err != nil {
		t.Fatal(err)
	}
	accounts := map[string]string{}
	for _, r := range res.Best {
		if r.Account == nil {
			t.Fatalf("%s carries no account", r.PostID)
		}
		accounts[r.PostID] = fmt.Sprintf("%s|%s|%s|%s", r.Account.ID, r.Account.Username, r.Account.DisplayName, r.Account.AvatarURL)
	}
	want := map[string]string{
		"nameless": "acc_nw|northwind|Northwind|https://cdn/nw.png",
		"named":    "acc_row|row_handle|Row Account|https://cdn/row.png",
		"manual":   "|||",
	}
	for id, w := range want {
		if accounts[id] != w {
			t.Errorf("%s account = %q, want %q", id, accounts[id], w)
		}
	}
}

func TestMessagesGrid(t *testing.T) {
	f := newSetFixture()
	pub := models.PostStatusPublished
	f.post("o1", "s1", "c1", "li", pub, dec(2), "z", 10)
	f.post("a1", "s1", "c1", "x", pub, dec(3), "z", 30)
	f.post("solo", "", "c1", "th", pub, dec(4), "z", 1)
	f.post("other", "", "c2", "li", pub, dec(4), "z", 1)
	res, _, err := f.svc.Messages(context.Background(), window(1, 10), "c1")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Platforms, []string{"x", "li", "th"}) || len(res.Rows) != 2 || res.Rows[0].PostID != "solo" {
		t.Fatalf("grid = %v, %d rows", res.Platforms, len(res.Rows))
	}
	if res.Rows[0].Cells["li"] != nil || res.Rows[1].Cells["x"] == nil {
		t.Errorf("cells = %+v", res.Rows)
	}
	if _, _, err := f.svc.Messages(context.Background(), window(1, 10), "nope"); !errors.Is(err, ErrCampaignNotFound) {
		t.Errorf("unknown campaign = %v", err)
	}
}

// Every read costs the same queries however many sets it covers.
func TestSetReadsRunAFixedNumberOfQueries(t *testing.T) {
	count := func(sets int) calls {
		f := newSetFixture()
		for i := range sets {
			piece := fmt.Sprintf("s%d", i)
			f.post("o"+piece, piece, "c1", "li", models.PostStatusPublished, dec(2), "z", i)
			f.post("a"+piece, piece, "c1", "x", models.PostStatusPublished, dec(3), "z", i)
		}
		if _, _, err := f.svc.PerformersByMessage(context.Background(), window(1, 10), nil, 5); err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.svc.Messages(context.Background(), window(1, 10), "c1"); err != nil {
			t.Fatal(err)
		}
		return f.calls
	}
	one, many := count(1), count(12)
	if fmt.Sprint(one) != fmt.Sprint(many) {
		t.Errorf("queries grow with the sets:\n1 set:   %v\n12 sets: %v", one, many)
	}
}
