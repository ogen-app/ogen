package post_assistant

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/usecase/analytics"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
)

// Platforms of the set tests: sqid-like ids, as the catalog has them.
var setPlatforms = []models.Platform{
	{ID: "pLI", Name: "LinkedIn", ZernioID: "linkedin", Enabled: true, PostTypes: models.PostTypeMap{"text-post": "Text"}},
	{ID: "pX", Name: "X", ZernioID: "twitter", Enabled: true, PostTypes: models.PostTypeMap{"text-post": "Text", "thread": "Thread"}},
	{ID: "pTH", Name: "Threads", ZernioID: "threads", Enabled: true, PostTypes: models.PostTypeMap{"text-post": "Text", "thread": "Thread"}},
	{ID: "pPI", Name: "Pinterest", ZernioID: "pinterest", Enabled: true, PostTypes: models.PostTypeMap{"image-post": "Image", "video": "Video"}},
	{ID: "pTG", Name: "Telegram", ZernioID: "telegram", Enabled: true, PostTypes: models.PostTypeMap{"text-post": "Text"}},
	{ID: "pFB", Name: "Facebook", ZernioID: "facebook", Enabled: false, PostTypes: models.PostTypeMap{"text-post": "Text"}},
}

// setPosts is the posts of the set tests, each read with its set as a post
// read carries it: members in creation order, with their current status.
type setPosts struct {
	repository.PostRepository
	mu     sync.Mutex
	posts  map[string]*models.Post
	order  []string
	behind map[string]bool
}

func (r *setPosts) GetByID(_ context.Context, id string) (*models.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p, ok := r.posts[id]
	if !ok {
		return nil, sql.ErrNoRows
	}
	return r.read(p), nil
}

func (r *setPosts) Query(_ context.Context, q models.PostQuery) ([]models.Post, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []models.Post
	for _, id := range r.order {
		if slices.Contains(q.IDs, id) {
			out = append(out, *r.read(r.posts[id]))
		}
	}
	return out, nil
}

// read is a copy of p with its set's summary.
func (r *setPosts) read(p *models.Post) *models.Post {
	cp := *p
	if p.PieceID == nil {
		return &cp
	}
	sum := &models.PieceSummary{ID: *p.PieceID}
	for _, id := range r.order {
		m := r.posts[id]
		if m.PieceID == nil || *m.PieceID != *p.PieceID {
			continue
		}
		if m.Piece != nil && m.Piece.IsOriginal {
			sum.OriginalPostID = m.ID
		}
		member := models.PieceMember{PostID: m.ID, PlatformID: m.PlatformID, SocialAccountID: m.SocialAccountID, PostType: m.PlatformPostType,
			Status: m.Status, ScheduledAt: m.ScheduledAt}
		if r.behind[m.ID] {
			member.BehindOriginal, member.OriginalChangedAt = true, new(time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))
		}
		sum.Members = append(sum.Members, member)
	}
	sum.Size, sum.IsOriginal = len(sum.Members), sum.OriginalPostID == p.ID
	cp.Piece = sum
	return &cp
}

// catalog is the platforms of the set tests.
type catalog struct{ repository.PlatformRepository }

func (catalog) List(context.Context) ([]models.Platform, error) {
	return slices.Clone(setPlatforms), nil
}

// setAccounts is the workspace's connected accounts.
type setAccounts struct {
	repository.SocialAccountRepository
	active []models.SocialAccount
}

func (r *setAccounts) ListActive(context.Context, string) ([]models.SocialAccount, error) {
	return slices.Clone(r.active), nil
}

func (r *setAccounts) ListByIDs(_ context.Context, ids []string) ([]models.SocialAccount, error) {
	var out []models.SocialAccount
	for _, a := range r.active {
		if slices.Contains(ids, a.ID) {
			out = append(out, a)
		}
	}
	return out, nil
}

// fakeAdapt writes each target's copy (dry run) or creates each draft,
// reporting each through Progress; fail fails the targets of an account id
// with a code.
type fakeAdapt struct {
	mu    sync.Mutex
	calls []fakeAdaptCall
	fail  map[string]string
	err   error
}

type fakeAdaptCall struct {
	postID string
	in     adapt.Input
}

func (a *fakeAdapt) Adapt(_ context.Context, postID string, in adapt.Input) (*adapt.Result, error) {
	a.mu.Lock()
	a.calls = append(a.calls, fakeAdaptCall{postID: postID, in: in})
	a.mu.Unlock()
	if a.err != nil {
		return nil, a.err
	}
	res := &adapt.Result{Posts: []*models.Post{}, Drafts: []adapt.Draft{}, Failed: []adapt.Failure{}}
	report := func(r adapt.TargetResult) {
		if in.Progress != nil {
			in.Progress(r)
		}
	}
	if len(in.Drafts) > 0 {
		for i, d := range in.Drafts {
			if code := a.fail[d.Target.SocialAccountID]; code != "" {
				res.Failed = append(res.Failed, adapt.Failure{Target: d.Target, Code: code})
				report(adapt.TargetResult{Target: d.Target, Code: code})
				continue
			}
			p := &models.Post{ID: fmt.Sprintf("new%d", i+1), CampaignID: "c1", Title: "Copy", PlatformID: d.Target.PlatformID,
				SocialAccountID: d.Target.SocialAccountID, PlatformPostType: d.Target.PostType, Status: models.PostStatusDraft,
				Content: d.Content, ScheduledAt: d.ScheduledAt}
			res.Posts = append(res.Posts, p)
			report(adapt.TargetResult{Target: d.Target, Post: p})
		}
		return res, nil
	}
	for i, t := range in.Targets {
		if code := a.fail[t.SocialAccountID]; code != "" {
			res.Failed = append(res.Failed, adapt.Failure{Target: t, Code: code})
			report(adapt.TargetResult{Target: t, Code: code})
			continue
		}
		t.PostType = cmpIf(t.PlatformID == "pPI", "image-post", "text-post")
		d := adapt.Draft{Target: t, Content: "**Copy** for " + t.PlatformID, ScheduledAt: new(time.Date(2026, 12, 30+i, 9, 0, 0, 0, time.UTC))}
		res.Drafts = append(res.Drafts, d)
		report(adapt.TargetResult{Target: t, Draft: &d})
	}
	return res, nil
}

// fakeDrift carries the change over by post, written from the post's text,
// or fails with the post's error; editsDuring is a text the post is edited
// to while its change is written. Applying saves version 4 unless the
// post's apply error says otherwise.
type fakeDrift struct {
	mu          sync.Mutex
	posts       *setPosts
	content     map[string]string
	errs        map[string]error
	applyErrs   map[string]error
	editsDuring map[string]string
	carried     []string
	applied     []string
	bases       []string
}

func (d *fakeDrift) CarryOver(_ context.Context, postID, _ string) (*drift.Proposal, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.carried = append(d.carried, postID)
	if err := d.errs[postID]; err != nil {
		return nil, err
	}
	d.posts.mu.Lock()
	defer d.posts.mu.Unlock()
	base := d.posts.posts[postID].Content
	if edit, ok := d.editsDuring[postID]; ok {
		d.posts.posts[postID].Content = edit
	}
	return &drift.Proposal{Base: base, Content: d.content[postID], FromVersionID: "v1", ToVersionID: "v8"}, nil
}

func (d *fakeDrift) ApplyCarryOver(_ context.Context, postID, _, _, baseDigest, _ string) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.applyErrs[postID]; err != nil {
		return 0, err
	}
	d.applied, d.bases = append(d.applied, postID), append(d.bases, baseDigest)
	return 4, nil
}

// fakeStats answers the figures of a set or of one post.
type fakeStats struct {
	pieceID, postID string
	reason          string
}

func (s *fakeStats) PieceStats(_ context.Context, pieceID string) (*analytics.PieceStatsResult, string, error) {
	s.pieceID = pieceID
	if s.reason != "" {
		return nil, s.reason, nil
	}
	return &analytics.PieceStatsResult{PieceID: new(pieceID)}, "", nil
}

func (s *fakeStats) PostAsPieceStats(_ context.Context, postID string) (*analytics.PieceStatsResult, string, error) {
	s.postID = postID
	return &analytics.PieceStatsResult{}, "", nil
}

// offers keeps what the tools offered.
type offers struct {
	mu   sync.Mutex
	rows []assistantkit.Proposal
}

func (o *offers) Propose(_ context.Context, p assistantkit.Proposal) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.rows = append(o.rows, p)
	return fmt.Sprintf("prop_%d", len(o.rows)), nil
}

// setFixture is a workspace with a campaign on LinkedIn, X, Threads and
// Pinterest, its connected accounts, and the post pack's services faked.
type setFixture struct {
	posts    *setPosts
	accounts *setAccounts
	campaign *models.Campaign
	versions *memVersions
	adapt    *fakeAdapt
	drift    *fakeDrift
	stats    *fakeStats
	offers   *offers
	events   map[SSEEventKind][]any
	eventsMu sync.Mutex
	// attachments is nil until a test attaches something: no repository.
	attachments *setAttachments
}

func newSetFixture() *setFixture {
	posts := &setPosts{posts: map[string]*models.Post{}, behind: map[string]bool{}}
	return &setFixture{
		posts: posts,
		accounts: &setAccounts{active: []models.SocialAccount{
			{ID: "li1", Platform: "linkedin", DisplayName: "Marta Diaz"},
			{ID: "x1", Platform: "twitter", Username: "acme"},
			{ID: "th1", Platform: "threads", Username: "acme.th"},
		}},
		campaign: &models.Campaign{ID: "c1", Name: "Launch", TargetPlatforms: models.CampaignPlatforms{{ID: "pLI"}, {ID: "pX"}, {ID: "pTH"}, {ID: "pPI"}}},
		versions: &memVersions{},
		adapt:    &fakeAdapt{fail: map[string]string{}},
		drift:    &fakeDrift{posts: posts, content: map[string]string{}, errs: map[string]error{}, applyErrs: map[string]error{}, editsDuring: map[string]string{}},
		stats:    &fakeStats{},
		offers:   &offers{},
		events:   map[SSEEventKind][]any{},
	}
}

// post adds a post in campaign c1.
func (f *setFixture) post(id, platformID, accountID string, status models.PostStatus, content string) *models.Post {
	p := &models.Post{ID: id, CampaignID: "c1", Title: "Post " + id, PlatformID: platformID, SocialAccountID: accountID,
		PlatformPostType: "text-post", Status: status, Content: content, CreatedBy: "u1"}
	f.posts.posts[id] = p
	f.posts.order = append(f.posts.order, id)
	return p
}

// link puts original and ids in set "pc1", original first.
func (f *setFixture) link(original string, ids ...string) {
	for _, id := range append([]string{original}, ids...) {
		f.posts.posts[id].PieceID = new("pc1")
	}
	f.posts.posts[original].Piece = &models.PieceSummary{IsOriginal: true}
}

func (f *setFixture) repos() PostAssistantRepos {
	r := PostAssistantRepos{Posts: f.posts, Accounts: f.accounts, Campaigns: oneCampaign{c: f.campaign}, Versions: f.versions, Platforms: catalog{}}
	if f.attachments != nil {
		r.Attachments = f.attachments
	}
	return r
}

// setAttachments are the fixture posts' attachments, by post.
type setAttachments struct {
	repository.PostAttachmentRepository
	byPost map[string][]models.PostAttachment
}

func (a *setAttachments) ListByPostID(_ context.Context, postID string) ([]models.PostAttachment, error) {
	return a.byPost[postID], nil
}

// noMedia gives the fixture an attachments repository with nothing in it.
func (f *setFixture) noMedia() {
	f.attachments = &setAttachments{byPost: map[string][]models.PostAttachment{}}
}

// attach gives post id an attachment of mimeType, and the fixture an
// attachments repository.
func (f *setFixture) attach(id, mimeType string) {
	if f.attachments == nil {
		f.noMedia()
	}
	f.attachments.byPost[id] = append(f.attachments.byPost[id], models.PostAttachment{PostID: id, MimeType: mimeType})
}

func (f *setFixture) config() PostAssistantFlowConfig {
	return PostAssistantFlowConfig{Adapt: f.adapt, Drift: f.drift, PieceStats: f.stats,
		ProfileID: func(context.Context) (string, error) { return "prof", nil }}
}

// ctxState is the turn state of f.ctx.
func (f *setFixture) ctxState(t *testing.T, postID string) *requestState {
	t.Helper()
	return getRequestState(f.ctx(t, postID))
}

// ctx is a turn on post postID, offering into f.offers.
func (f *setFixture) ctx(t *testing.T, postID string) context.Context {
	t.Helper()
	cfg := f.config()
	st := &requestState{postID: postID, repos: f.repos(), platforms: setPlatforms, actor: "u1",
		adaptSvc: cfg.Adapt, drift: cfg.Drift, pieceStats: cfg.PieceStats, profileID: cfg.ProfileID}
	st.onEvent = func(kind SSEEventKind, data any) {
		f.eventsMu.Lock()
		defer f.eventsMu.Unlock()
		f.events[kind] = append(f.events[kind], data)
	}
	return withRequestState(assistantkit.WithProposalSink(t.Context(), f.offers), st)
}
