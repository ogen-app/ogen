package assetanalysis_test

import (
	"context"
	"database/sql"
	"errors"
	"expvar"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/pgvector/pgvector-go"
	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/entitlements"
	"github.com/ogen-app/ogen/src/domain/ideafit"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/asset_analysis"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/pgtest"
	"github.com/ogen-app/ogen/src/usecase/assetanalysis"
)

const tenant = models.DefaultTenantID

type fixture struct {
	db    *bun.DB
	ctx   context.Context
	repos assetanalysis.Repos
	svc   *assetanalysis.Service
	stub  *stubAnalyzer
	jobs  *jobRecorder
}

// stubAnalyzer answers with reply and records each request.
type stubAnalyzer struct {
	mu    sync.Mutex
	reqs  []asset_analysis.AnalyzeRequest
	reply func(req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error)
}

func (s *stubAnalyzer) analyze(_ context.Context, req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	s.mu.Unlock()
	return s.reply(req)
}

type queued struct {
	assetID    string
	campaignID string
	reason     string
}

// editDebounce is the fixture's asset-edit debounce.
const editDebounce = 5 * time.Minute

type jobRecorder struct {
	analyses []queued
	at       []time.Time
	rebriefs []string
	distills []string
}

func (j *jobRecorder) EnqueueDistillIdeas(_ context.Context, _, runID string) error {
	j.distills = append(j.distills, runID)
	return nil
}

func (j *jobRecorder) EnqueueAnalyzeAsset(_ context.Context, _, assetID string, campaignID *string, reason string, at time.Time) error {
	q := queued{assetID: assetID, reason: reason}
	if campaignID != nil {
		q.campaignID = *campaignID
	}
	j.analyses = append(j.analyses, q)
	j.at = append(j.at, at)
	return nil
}

func (j *jobRecorder) EnqueueReanalyzeCampaign(_ context.Context, _, campaignID string, _ time.Time) error {
	j.rebriefs = append(j.rebriefs, campaignID)
	return nil
}

func answer(ideas ...string) func(asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
	return func(req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
		a := asset_analysis.Analysis{Language: "en", Gist: "Gist of " + req.Source.Title, Summary: "Summary of " + req.Source.Title, KeyPoints: []string{"k"}}
		for _, title := range ideas {
			a.Ideas = append(a.Ideas, asset_analysis.Idea{Title: title, Angle: "angle", Rationale: "why", SourceLabels: []string{"Part 1"}})
		}
		if req.Lens.Campaign != nil {
			a.Relevance = &asset_analysis.Relevance{Score: 70, Why: "fits"}
		}
		return &asset_analysis.AnalyzeResponse{Analysis: a, Strategy: asset_analysis.StrategyFull, SourceTokens: 10, ModelID: "test-model"}, nil
	}
}

func newFixture(t *testing.T, limiter *entitlements.Limiter) *fixture {
	t.Helper()
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	// One connection with FKs off, so assets and campaigns need no users or
	// campaign types.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec("SET session_replication_role = replica"); err != nil {
		t.Fatal(err)
	}
	repos := assetanalysis.Repos{
		Analyses:  repository.NewAssetAnalysisRepository(db),
		Assets:    repository.NewAssetRepository(db, repository.NewTagRepository(db), repository.NewAssetFileRepository(db)),
		Chunks:    repository.NewAssetChunksRepository(db),
		Campaigns: repository.NewCampaignRepository(db, repository.NewTagRepository(db), repository.NewPlatformRepository(db), repository.NewCampaignTypeRepository(db)),
		Posts:     repository.NewPostRepository(db),
		Ideas:     repository.NewIdeaRepository(db),
		Brands:    repository.NewBrandRepository(db),
		Tenants:   repository.NewTenantRepository(db),
		Distills:  repository.NewIdeaDistillRepository(db),
	}
	f := &fixture{
		db:    db,
		ctx:   tenantctx.With(context.Background(), tenant),
		repos: repos,
		svc:   assetanalysis.New(db, repos, limiter, nil),
		stub:  &stubAnalyzer{reply: answer("Idea one", "Idea two")},
		jobs:  &jobRecorder{},
	}
	f.svc.SetAnalyzer(f.stub.analyze)
	f.svc.SetJobs(f.jobs, time.Minute, editDebounce)
	return f
}

func (f *fixture) seedAsset(t *testing.T, id, assetType, status, content string) {
	t.Helper()
	now := time.Now().UTC()
	a := &models.Asset{
		ID: id, Title: "Asset " + id, Content: content, Status: status, Type: new(assetType),
		TagIDs: models.StringSlice{}, CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if _, err := f.db.NewInsert().Model(a).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) seedCampaign(t *testing.T, id string, assetIDs ...string) {
	t.Helper()
	now := time.Now().UTC()
	c := &models.Campaign{
		ID: id, Name: "Campaign " + id, Description: "d", TargetPersona: "p", KeyMessages: "first message",
		ToneGuidelines: "t", AssetIDs: models.StringSlice(assetIDs), TargetPlatforms: models.CampaignPlatforms{},
		CampaignTypeID: "ctype", Language: "en", PublishingTime: "09:00", PublishingDays: models.StringSlice{},
		GoalCadence: "month", Status: models.StatusActive, Currency: "USD", TagIDs: models.StringSlice{},
		CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if err := f.repos.Campaigns.Create(f.ctx, c); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) lens(t *testing.T, assetID string, campaignID *string) *models.AssetAnalysis {
	t.Helper()
	a, err := f.repos.Analyses.GetLens(f.ctx, assetID, campaignID)
	if err != nil {
		t.Fatalf("lens %s/%v: %v", assetID, campaignID, err)
	}
	return a
}

func (f *fixture) ideaTitles(t *testing.T, assetID string) []string {
	t.Helper()
	ideas, err := f.repos.Ideas.List(f.ctx, repository.IdeaListFilter{AssetID: assetID})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, i := range ideas {
		out = append(out, i.Title)
	}
	return out
}

func run(t *testing.T, f *fixture, assetID string, campaignID *string) {
	t.Helper()
	if err := f.svc.Run(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: assetID, CampaignID: campaignID}, assetanalysis.ReasonIngested); err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestRunWorkspaceLensStoresAnalysisAndIdeas(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.\n\nSecond paragraph.")

	run(t, f, "md-1", nil)

	a := f.lens(t, "md-1", nil)
	if a.Status != models.AssetAnalysisStatusReady || a.Gist != "Gist of Asset md-1" || a.Summary != "Summary of Asset md-1" || a.ModelID != "test-model" ||
		a.Strategy == nil || *a.Strategy != models.AssetAnalysisStrategyFull || a.AnalyzedAt == nil {
		t.Fatalf("lens = %+v", a)
	}
	req := f.stub.reqs[0]
	if len(req.Source.Segments) != 1 || req.Source.Segments[0].Label != "Part 1" || req.Lens.Campaign != nil {
		t.Fatalf("request = %+v", req)
	}
	ideas, err := f.repos.Ideas.List(f.ctx, repository.IdeaListFilter{AssetID: "md-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(ideas) != 2 || ideas[0].CampaignID != nil || ideas[0].CreatedByName != "Ogen" ||
		ideas[0].Note != "angle\n\nwhy\n\nSources: Part 1" || ideas[0].Verdict != nil {
		t.Fatalf("ideas = %+v", ideas)
	}
	if i := ideas[0]; i.SourceAsset == nil || i.SourceAsset.ID != "md-1" || i.Angle == nil || *i.Angle != "angle" ||
		i.Rationale == nil || *i.Rationale != "why" || !slices.Equal(i.Sources, []string{"Part 1"}) || i.Author != nil {
		t.Fatalf("idea fields = %+v", i)
	}
	runs, err := f.repos.Analyses.CountRunsSince(f.ctx, time.Now().Add(-time.Hour))
	if err != nil || runs != 1 {
		t.Fatalf("runs = %d, %v", runs, err)
	}

	run(t, f, "md-1", nil)
	if len(f.stub.reqs) != 1 {
		t.Fatalf("an unchanged re-run called the model again (%d calls)", len(f.stub.reqs))
	}
}

func TestRunCampaignLensRerunsOnBriefChange(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "doc-1", models.AssetTypeDocument, models.AssetStatusReady, "")
	f.seedAsset(t, "doc-2", models.AssetTypeDocument, models.AssetStatusReady, "")
	if err := f.repos.Chunks.UpsertChunks(f.ctx, "doc-1", []models.AssetChunk{
		{ID: "c1", AssetID: "doc-1", ChunkIndex: 0, Content: "Slide text", TokenCount: 3, SourceLabel: new("Slide 1"),
			Embedding: pgvector.NewHalfVector(make([]float32, 3072))},
	}); err != nil {
		t.Fatal(err)
	}
	f.seedCampaign(t, "camp-1", "doc-1", "doc-2")
	camp := "camp-1"

	run(t, f, "doc-1", &camp)

	req := f.stub.reqs[0]
	if req.Lens.Campaign == nil || req.Lens.Campaign.KeyMessages != "first message" || req.Source.Segments[0].Label != "Slide 1" {
		t.Fatalf("campaign request = %+v", req)
	}
	a := f.lens(t, "doc-1", &camp)
	if a.Result.Relevance == nil || a.Result.Relevance.Score != 70 || a.CampaignName == nil {
		t.Fatalf("campaign lens = %+v", a)
	}
	ideas, _ := f.repos.Ideas.List(f.ctx, repository.IdeaListFilter{CampaignID: camp})
	if len(ideas) != 2 {
		t.Fatalf("campaign ideas = %d", len(ideas))
	}
	// Ideas inserted together share created_at, so pick by title, not position.
	i := slices.IndexFunc(ideas, func(idea models.Idea) bool { return idea.Title == "Idea one" })
	if i < 0 {
		t.Fatalf("no %q among %+v", "Idea one", ideas)
	}
	now := time.Now().UTC()
	ideas[i].Verdict, ideas[i].DecidedAt = new(models.IdeaVerdictYes), &now
	if _, err := f.repos.Ideas.Update(f.ctx, &ideas[i], "verdict", "decided_at"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.db.NewUpdate().Model((*models.Campaign)(nil)).Set("key_messages = 'new message'").Where("id = ?", camp).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.stub.reply = answer("Idea three")
	run(t, f, "doc-1", &camp)

	if len(f.stub.reqs) != 2 {
		t.Fatalf("a brief change did not re-run the lens")
	}
	got := f.ideaTitles(t, "doc-1")
	slices.Sort(got)
	if !slices.Equal(got, []string{"Idea one", "Idea three"}) {
		t.Fatalf("ideas after re-run = %v, want the triaged one kept and the new one", got)
	}
	if existing := f.stub.reqs[1].Lens.ExistingIdeas; !slices.Contains(existing, "Idea one") || slices.Contains(existing, "Idea two") {
		t.Fatalf("existing ideas = %v, want the triaged one only", existing)
	}
}

// An idea keeps where its first cited passage is, read back on its source
// asset: the first chunk with that label when labels repeat. An idea citing
// nothing, or a body without chunks, has no passage.
func TestRunIdeasKeepTheirPassage(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "pdf-1", models.AssetTypePDF, models.AssetStatusReady, "")
	p3, p5, p6 := 3, 5, 6
	zero := pgvector.NewHalfVector(make([]float32, 3072))
	if err := f.repos.Chunks.UpsertChunks(f.ctx, "pdf-1", []models.AssetChunk{
		{ID: "pdf-1:0", AssetID: "pdf-1", ChunkIndex: 0, Content: "Intro", TokenCount: 1, PageStart: &p3, PageEnd: &p3, Embedding: zero},
		{ID: "pdf-1:1", AssetID: "pdf-1", ChunkIndex: 1, Content: "More of page 3", TokenCount: 1, PageStart: &p3, PageEnd: &p3, Embedding: zero},
		{ID: "pdf-1:2", AssetID: "pdf-1", ChunkIndex: 2, Content: "Pricing", TokenCount: 1, PageStart: &p5, PageEnd: &p6, Embedding: zero},
	}); err != nil {
		t.Fatal(err)
	}
	f.stub.reply = func(req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
		return &asset_analysis.AnalyzeResponse{Analysis: asset_analysis.Analysis{Gist: "g", Ideas: []asset_analysis.Idea{
			{Title: "Pricing", SourceLabels: []string{"pp. 5–6", "p. 3"}},
			{Title: "Intro", SourceLabels: []string{"p. 3"}},
			{Title: "Uncited"},
		}}, ModelID: "test-model"}, nil
	}

	run(t, f, "pdf-1", nil)

	ideas := scoredIdeas(t, f, "pdf-1")
	if a := ideas["Pricing"].SourceAsset; a == nil || *a.ChunkID != "pdf-1:2" || *a.Label != "pp. 5–6" || *a.Page != 5 || *a.PageEnd != 6 {
		t.Fatalf("pricing passage = %+v", a)
	}
	if loc := ideas["Intro"].SourceLocator; loc == nil || loc.ChunkID != "pdf-1:0" || *loc.Page != 3 || loc.PageEnd != nil {
		t.Fatalf("intro passage = %+v", loc)
	}
	if a := ideas["Uncited"].SourceAsset; ideas["Uncited"].SourceLocator != nil || a == nil || a.Page != nil || a.ChunkID != nil {
		t.Fatalf("uncited passage = %+v", a)
	}

	f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "A body without chunks.")
	f.stub.reply = answer("From a body")
	run(t, f, "md-2", nil)
	if body := scoredIdeas(t, f, "md-2")["From a body"]; body.SourceLocator != nil || body.SourceAsset == nil || body.SourceAsset.Page != nil {
		t.Fatalf("body passage = %+v", body.SourceAsset)
	}
}

// rated rates every criterion of the lens kind (with phases) at level.
func rated(kind ideafit.LensKind, level int, caps ...ideafit.Cap) *asset_analysis.IdeaFit {
	f := &asset_analysis.IdeaFit{Criteria: map[string]ideafit.Rating{}, Caps: append([]ideafit.Cap{}, caps...)}
	for _, c := range ideafit.Criteria(kind, true) {
		f.Criteria[c.Key] = ideafit.Rating{Level: level, Why: "because"}
	}
	return f
}

// answerFits answers with one idea per title, rated with the matching fit.
func answerFits(titles []string, fits []*asset_analysis.IdeaFit) func(asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
	return func(req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
		resp, err := answer(titles...)(req)
		for i := range resp.Analysis.Ideas {
			resp.Analysis.Ideas[i].Fit = fits[i]
		}
		return resp, err
	}
}

func scoredIdeas(t *testing.T, f *fixture, assetID string) map[string]models.Idea {
	t.Helper()
	ideas, err := f.repos.Ideas.List(f.ctx, repository.IdeaListFilter{AssetID: assetID})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]models.Idea{}
	for _, i := range ideas {
		out[i.Title] = i
	}
	return out
}

func scoreOf(i models.Idea) any {
	if i.FitScore == nil {
		return nil
	}
	return *i.FitScore
}

func TestRunScoresIdeasAndDerivesRelevance(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "Some text.")
	f.seedCampaign(t, "camp-1", "md-1")
	camp := "camp-1"
	c := ideafit.LensCampaign
	partial := &asset_analysis.IdeaFit{Criteria: map[string]ideafit.Rating{"evidence": {Level: 5}}, Caps: []ideafit.Cap{}}
	f.stub.reply = answerFits(
		[]string{"Best", "Middling", "Weak", "Capped", "Unrated", "Partial"},
		[]*asset_analysis.IdeaFit{rated(c, 5), rated(c, 3), rated(c, 1), rated(c, 5, ideafit.CapGuardrailBreach), nil, partial},
	)
	highBand := func() int64 {
		if v, ok := expvar.Get("ogen_asset_analysis_ideas_scored_total").(*expvar.Map).Get("campaign/high").(*expvar.Int); ok {
			return v.Value()
		}
		return 0
	}
	before := highBand()

	run(t, f, "md-1", &camp)

	ideas := scoredIdeas(t, f, "md-1")
	want := map[string]any{"Best": 100, "Middling": 55, "Weak": 10, "Capped": ideafit.CappedMax, "Unrated": nil, "Partial": nil}
	for title, score := range want {
		if got := scoreOf(ideas[title]); got != score {
			t.Errorf("%s: fit_score = %v, want %v", title, got, score)
		}
	}
	best := ideas["Best"]
	if b := best.FitBreakdown; b == nil || b.Lens != ideafit.LensCampaign || b.CampaignID == nil || *b.CampaignID != camp ||
		len(b.Criteria) != 7 || best.FitRubricVersion == nil || *best.FitRubricVersion != ideafit.RubricVersion {
		t.Errorf("best idea breakdown = %+v, version %v", b, best.FitRubricVersion)
	}
	if u := ideas["Unrated"]; u.FitBreakdown != nil || u.FitRubricVersion != nil {
		t.Errorf("unrated idea has a breakdown: %+v", u.FitBreakdown)
	}
	if p := ideas["Partial"]; p.FitBreakdown == nil || p.FitBreakdown.Criteria["evidence"].Level != 5 {
		t.Errorf("partial idea lost its breakdown: %+v", p.FitBreakdown)
	}
	if got := f.lens(t, "md-1", &camp).Result.Relevance; got == nil || got.Score != 65 || got.Why != "fits" {
		t.Errorf("relevance = %+v, want the mean of the top three (100, 55, 39) with the model's why", got)
	}
	if highBand() <= before {
		t.Error("the high-band counter did not move")
	}

	// A triaged idea keeps the score it was given; the rest are replaced.
	best.Verdict, best.DecidedAt = new(models.IdeaVerdictYes), new(time.Now().UTC())
	if _, err := f.repos.Ideas.Update(f.ctx, &best, "verdict", "decided_at"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.NewUpdate().Model((*models.Campaign)(nil)).Set("key_messages = 'new'").Where("id = ?", camp).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	f.stub.reply = answerFits([]string{"Fresh"}, []*asset_analysis.IdeaFit{rated(c, 4)})
	run(t, f, "md-1", &camp)
	ideas = scoredIdeas(t, f, "md-1")
	if len(ideas) != 2 || scoreOf(ideas["Best"]) != 100 || scoreOf(ideas["Fresh"]) != 78 {
		t.Errorf("after re-run: Best=%v Fresh=%v (%d ideas)", scoreOf(ideas["Best"]), scoreOf(ideas["Fresh"]), len(ideas))
	}
	if got := f.lens(t, "md-1", &camp).Result.Relevance; got == nil || got.Score != 78 {
		t.Errorf("relevance after re-run = %+v, want the new idea's 78", got)
	}
}

func TestRunWorkspaceLensScoresWithoutRelevance(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "Some text.")
	f.stub.reply = answerFits([]string{"Only"}, []*asset_analysis.IdeaFit{rated(ideafit.LensWorkspace, 4)})

	run(t, f, "md-1", nil)

	idea := scoredIdeas(t, f, "md-1")["Only"]
	if scoreOf(idea) != 78 || idea.FitBreakdown == nil || idea.FitBreakdown.Lens != ideafit.LensWorkspace || idea.FitBreakdown.CampaignID != nil {
		t.Errorf("workspace idea = %v %+v", scoreOf(idea), idea.FitBreakdown)
	}
	if r := f.lens(t, "md-1", nil).Result.Relevance; r != nil {
		t.Errorf("workspace lens has relevance %+v", r)
	}
}

func TestRunLensCarriesDatesAndActiveCampaigns(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "Some text.")
	today := time.Now().UTC().Truncate(24 * time.Hour)
	set := func(id, sets string, args ...any) {
		t.Helper()
		if _, err := f.db.NewUpdate().Model((*models.Campaign)(nil)).Set(sets, args...).Where("id = ?", id).Exec(f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"old", "ended", "paused", "draft", "dated"} {
		f.seedCampaign(t, id)
		set(id, "created_at = ?", today.Add(time.Duration(i)*time.Hour))
	}
	set("ended", "end_date = ?", today.AddDate(0, 0, -1))
	set("paused", "status = ?", models.StatusPaused)
	set("draft", "status = ?, end_date = ?", models.StatusDraft, today)
	set("dated", "start_date = ?, end_date = ?", today.AddDate(0, 0, 3), today.AddDate(0, 1, 0))

	run(t, f, "md-1", nil)
	lens := f.stub.reqs[0].Lens
	var names []string
	for _, c := range lens.ActiveCampaigns {
		names = append(names, c.Name)
	}
	if want := []string{"Campaign dated", "Campaign draft", "Campaign old"}; !slices.Equal(names, want) {
		t.Errorf("active campaigns = %v, want %v (newest first, no ended or paused)", names, want)
	}
	if lens.Today != today.Format(time.DateOnly) {
		t.Errorf("today = %q", lens.Today)
	}

	camp := "dated"
	set(camp, "asset_ids = ?", `["md-1"]`)
	run(t, f, "md-1", &camp)
	got := f.stub.reqs[1].Lens
	if got.Campaign == nil || got.Campaign.StartDate != today.AddDate(0, 0, 3).Format(time.DateOnly) ||
		got.Campaign.EndDate != today.AddDate(0, 1, 0).Format(time.DateOnly) {
		t.Fatalf("campaign brief = %+v, want the campaign dates", got.Campaign)
	}
	if got.ActiveCampaigns != nil {
		t.Errorf("campaign lens lists active campaigns: %v", got.ActiveCampaigns)
	}
}

func TestRunSkipsGoneOrIneligibleTargets(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "img-1", models.AssetTypeImage, models.AssetStatusReady, "a photo")
	f.seedAsset(t, "pdf-1", models.AssetTypePDF, models.AssetStatusProcessing, "")
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.seedCampaign(t, "camp-1")
	camp := "camp-1"

	run(t, f, "img-1", nil)
	run(t, f, "pdf-1", nil)
	run(t, f, "missing", nil)
	run(t, f, "md-1", &camp) // not attached
	if len(f.stub.reqs) != 0 {
		t.Fatalf("model called %d times for nothing analysable", len(f.stub.reqs))
	}
}

func TestRunStoresAnEmptyAnalysisForSilentSources(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "audio-1", models.AssetTypeAudio, models.AssetStatusPartial, "")

	run(t, f, "audio-1", nil)

	a := f.lens(t, "audio-1", nil)
	if a.Status != models.AssetAnalysisStatusReady || a.Summary != "" || a.Strategy != nil || len(f.stub.reqs) != 0 {
		t.Fatalf("lens = %+v, calls = %d", a, len(f.stub.reqs))
	}
}

// A new note is created with a blank body. Once it has a title its chunks
// hold the title alone, which is not something to read.
func TestRunStoresAnEmptyAnalysisForABlankNote(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-blank", models.AssetTypeMarkdown, models.AssetStatusReady, " ")
	if err := f.repos.Chunks.UpsertChunks(f.ctx, "md-blank", []models.AssetChunk{
		{ID: "c1", AssetID: "md-blank", ChunkIndex: 0, Content: "Asset md-blank", TokenCount: 3,
			Embedding: pgvector.NewHalfVector(make([]float32, 3072))},
	}); err != nil {
		t.Fatal(err)
	}

	run(t, f, "md-blank", nil)

	a := f.lens(t, "md-blank", nil)
	if a.Status != models.AssetAnalysisStatusReady || a.Summary != "" || len(f.stub.reqs) != 0 {
		t.Fatalf("lens = %s %q, calls = %d; want an empty reading and no model call", a.Status, a.Summary, len(f.stub.reqs))
	}
}

func TestRunSettlesFlowFailures(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		status  models.AssetAnalysisStatus
		code    string
		wantErr bool
		runs    int64
	}{
		{"empty source", &asset_analysis.ValidationError{Msg: "empty"}, models.AssetAnalysisStatusFailed, models.AnalysisCodeEmptySource, false, 0},
		{"invalid output", &asset_analysis.AIError{Msg: "bad", Invalid: true}, models.AssetAnalysisStatusFailed, models.AnalysisCodeInvalidOutput, false, 1},
		{"refused", &asset_analysis.AIError{Msg: "declined", Refused: true}, models.AssetAnalysisStatusFailed, models.AnalysisCodeModelRefused, false, 1},
		{"transient", &asset_analysis.AIError{Msg: "503"}, models.AssetAnalysisStatusPending, "", true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, nil)
			f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
			f.stub.reply = func(asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) { return nil, tc.err }

			err := f.svc.Run(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: "md-1"}, assetanalysis.ReasonIngested)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
			a := f.lens(t, "md-1", nil)
			if a.Status != tc.status || a.FailureCode != tc.code {
				t.Fatalf("status = %s/%s, want %s/%s", a.Status, a.FailureCode, tc.status, tc.code)
			}
			if runs, _ := f.repos.Analyses.CountRunsSince(f.ctx, time.Now().Add(-time.Hour)); runs != tc.runs {
				t.Fatalf("runs counted = %d, want %d", runs, tc.runs)
			}
			if tc.wantErr {
				f.svc.Fail(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: "md-1"}, err)
				if a := f.lens(t, "md-1", nil); a.Status != models.AssetAnalysisStatusFailed || a.FailureCode != models.AnalysisCodeModelUnavailable {
					t.Fatalf("after Fail = %s/%s", a.Status, a.FailureCode)
				}
			}
		})
	}
}

// gateResolver serves a fixed set of entitlement values.
type gateResolver struct {
	values []entitlements.EntitlementValue
}

func (g gateResolver) ResolveCurrent(context.Context, string) (*entitlements.Resolution, error) {
	return &entitlements.Resolution{Entitlements: g.values}, nil
}

func entitlement(key string, value any) entitlements.EntitlementValue {
	return entitlements.EntitlementValue{Feature: entitlements.Feature{Key: key}, Value: value}
}

func TestRunHonoursTheTierGates(t *testing.T) {
	cat, err := entitlements.LoadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	t.Run("feature off", func(t *testing.T) {
		limiter := entitlements.NewLimiter(gateResolver{[]entitlements.EntitlementValue{entitlement(assetanalysis.FeatureAnalysis, false)}}, cat, entitlements.ModeEnforce)
		f := newFixture(t, limiter)
		f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		run(t, f, "md-1", nil)
		if a := f.lens(t, "md-1", nil); a.Status != models.AssetAnalysisStatusSkipped || a.FailureCode != models.AnalysisCodeEntitlementDisabled || len(f.stub.reqs) != 0 {
			t.Fatalf("lens = %s/%s calls=%d", a.Status, a.FailureCode, len(f.stub.reqs))
		}
	})
	t.Run("monthly cap reached", func(t *testing.T) {
		limiter := entitlements.NewLimiter(gateResolver{[]entitlements.EntitlementValue{entitlement(assetanalysis.FeatureMonthlyRuns, float64(1))}}, cat, entitlements.ModeEnforce)
		f := newFixture(t, limiter)
		limiter.Register(assetanalysis.FeatureMonthlyRuns, entitlements.CounterFunc(func(ctx context.Context, _ string) (int64, error) {
			return f.repos.Analyses.CountRunsSince(ctx, time.Now().Add(-time.Hour))
		}))
		f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "more text")
		run(t, f, "md-1", nil)
		run(t, f, "md-2", nil)
		if a := f.lens(t, "md-2", nil); a.Status != models.AssetAnalysisStatusSkipped || a.FailureCode != models.AnalysisCodeLimitReached || len(f.stub.reqs) != 1 {
			t.Fatalf("second lens = %s/%s calls=%d", a.Status, a.FailureCode, len(f.stub.reqs))
		}
		if err := f.svc.Retry(f.ctx, tenant, "md-2", nil); err != nil {
			t.Fatalf("retry a skipped lens: %v", err)
		}
		if err := f.svc.Retry(f.ctx, tenant, "md-1", nil); !errors.Is(err, assetanalysis.ErrNotRetryable) {
			t.Fatalf("retry a ready lens: %v", err)
		}
	})
	t.Run("backfill is not metered", func(t *testing.T) {
		limiter := entitlements.NewLimiter(gateResolver{[]entitlements.EntitlementValue{entitlement(assetanalysis.FeatureMonthlyRuns, float64(1))}}, cat, entitlements.ModeEnforce)
		f := newFixture(t, limiter)
		limiter.Register(assetanalysis.FeatureMonthlyRuns, entitlements.CounterFunc(func(ctx context.Context, _ string) (int64, error) {
			return f.repos.Analyses.CountRunsSince(ctx, time.Now().Add(-time.Hour))
		}))
		f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "more text")
		run(t, f, "md-1", nil)
		if err := f.svc.Run(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: "md-2"}, assetanalysis.ReasonBackfill); err != nil {
			t.Fatal(err)
		}
		if a := f.lens(t, "md-2", nil); a.Status != models.AssetAnalysisStatusReady || len(f.stub.reqs) != 2 {
			t.Fatalf("backfilled lens = %s/%s calls=%d", a.Status, a.FailureCode, len(f.stub.reqs))
		}
		if n, _ := f.repos.Analyses.CountRunsSince(f.ctx, time.Now().Add(-time.Hour)); n != 1 {
			t.Fatalf("recorded runs = %d, want only the metered one", n)
		}
	})
	t.Run("backfill still honours the feature gate", func(t *testing.T) {
		limiter := entitlements.NewLimiter(gateResolver{[]entitlements.EntitlementValue{entitlement(assetanalysis.FeatureAnalysis, false)}}, cat, entitlements.ModeEnforce)
		f := newFixture(t, limiter)
		f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		if err := f.svc.Run(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: "md-1"}, assetanalysis.ReasonBackfill); err != nil {
			t.Fatal(err)
		}
		if a := f.lens(t, "md-1", nil); a.Status != models.AssetAnalysisStatusSkipped || a.FailureCode != models.AnalysisCodeEntitlementDisabled {
			t.Fatalf("lens = %s/%s", a.Status, a.FailureCode)
		}
	})
}

func TestSchedulingQueuesEveryLens(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "pdf-1", models.AssetTypePDF, models.AssetStatusReady, "")
	f.seedAsset(t, "pdf-2", models.AssetTypePDF, models.AssetStatusProcessing, "")
	f.seedCampaign(t, "camp-a", "pdf-1")
	f.seedCampaign(t, "camp-b", "pdf-1")

	f.svc.ScheduleAsset(f.ctx, tenant, "pdf-1")
	if len(f.jobs.analyses) != 3 {
		t.Fatalf("queued = %+v, want the workspace lens and two campaign lenses", f.jobs.analyses)
	}
	if all, _ := f.repos.Analyses.ListByAsset(f.ctx, "pdf-1"); len(all) != 3 || all[0].Status != models.AssetAnalysisStatusPending {
		t.Fatalf("pending lenses = %+v", all)
	}

	f.jobs.analyses = nil
	f.svc.ScheduleAttached(f.ctx, tenant, "camp-a", []string{"pdf-1", "pdf-2"})
	if len(f.jobs.analyses) != 1 || f.jobs.analyses[0] != (queued{"pdf-1", "camp-a", assetanalysis.ReasonAttached}) {
		t.Fatalf("attach queued = %+v, want only the ready asset", f.jobs.analyses)
	}

	f.svc.Detach(f.ctx, tenant, "camp-a", []string{"pdf-1"})
	camp := "camp-a"
	if _, err := f.repos.Analyses.GetLens(f.ctx, "pdf-1", &camp); err == nil {
		t.Fatal("detached lens survived")
	}

	f.svc.ScheduleRebrief(f.ctx, tenant, "camp-b")
	f.jobs.analyses = nil
	if err := f.svc.Rebrief(f.ctx, tenant, "camp-b"); err != nil {
		t.Fatal(err)
	}
	if len(f.jobs.rebriefs) != 1 || len(f.jobs.analyses) != 1 || f.jobs.analyses[0].reason != assetanalysis.ReasonBrief {
		t.Fatalf("rebrief = %v, queued = %+v", f.jobs.rebriefs, f.jobs.analyses)
	}
}

func TestScheduleEditedDebouncesWithoutTouchingTheLens(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First draft.")
	f.seedAsset(t, "md-new", models.AssetTypeMarkdown, models.AssetStatusReady, "Half a thought")
	f.seedCampaign(t, "camp-a", "md-1")
	run(t, f, "md-1", nil)

	before := time.Now()
	f.svc.ScheduleEdited(f.ctx, tenant, "md-1")
	f.svc.ScheduleEdited(f.ctx, tenant, "md-new")
	want := []queued{
		{"md-1", "", assetanalysis.ReasonEdited},
		{"md-1", "camp-a", assetanalysis.ReasonEdited},
		{"md-new", "", assetanalysis.ReasonEdited},
	}
	if !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want %+v", f.jobs.analyses, want)
	}
	for _, at := range f.jobs.at {
		if at.Before(before.Add(editDebounce)) {
			t.Fatalf("queued to run at %v, want a debounce after %v", at, before)
		}
	}
	if a := f.lens(t, "md-1", nil); a.Status != models.AssetAnalysisStatusReady {
		t.Fatalf("an edit flipped the ready lens to %s before its run", a.Status)
	}
	if _, err := f.repos.Analyses.GetLens(f.ctx, "md-new", nil); err == nil {
		t.Fatal("an edit created the new note's lens before its run")
	}
}

func TestEditWaitIsTheRestOfTheDebounce(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	l := assetanalysis.Lens{TenantID: tenant, AssetID: "md-1"}

	if wait, changed := f.svc.EditWait(f.ctx, l, time.Time{}); !changed || wait <= editDebounce-time.Minute || wait > editDebounce {
		t.Fatalf("wait right after an edit = %v/%t, want about %v", wait, changed, editDebounce)
	}
	if _, changed := f.svc.EditWait(f.ctx, l, time.Now().Add(time.Minute)); changed {
		t.Fatal("an asset last edited before since reported a change")
	}
	if _, err := f.db.NewUpdate().Model((*models.Asset)(nil)).
		Set("updated_at = ?", time.Now().Add(-editDebounce-time.Second)).
		Where("id = ?", "md-1").Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	if wait, _ := f.svc.EditWait(f.ctx, l, time.Time{}); wait != 0 {
		t.Fatalf("wait after a quiet debounce = %v, want 0", wait)
	}
	if wait, changed := f.svc.EditWait(f.ctx, assetanalysis.Lens{TenantID: tenant, AssetID: "gone"}, time.Time{}); wait != 0 || changed {
		t.Fatalf("wait for a deleted asset = %v/%t, want none", wait, changed)
	}
}

func TestRetryStartsAMissingLens(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.seedAsset(t, "md-busy", models.AssetTypeMarkdown, models.AssetStatusProcessing, "text")
	f.seedCampaign(t, "camp-a", "md-1")
	f.seedCampaign(t, "camp-b")

	if err := f.svc.Retry(f.ctx, tenant, "md-1", nil); err != nil {
		t.Fatalf("start the workspace lens: %v", err)
	}
	if err := f.svc.Retry(f.ctx, tenant, "md-1", new("camp-a")); err != nil {
		t.Fatalf("start the campaign lens: %v", err)
	}
	want := []queued{{"md-1", "", assetanalysis.ReasonRetry}, {"md-1", "camp-a", assetanalysis.ReasonRetry}}
	if !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want %+v", f.jobs.analyses, want)
	}
	for _, campaignID := range []*string{nil, new("camp-a")} {
		if a := f.lens(t, "md-1", campaignID); a.Status != models.AssetAnalysisStatusPending {
			t.Fatalf("started lens %v = %s, want pending", campaignID, a.Status)
		}
	}
	if err := f.svc.Retry(f.ctx, tenant, "md-1", new("camp-b")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("retry for a campaign without the asset: %v, want sql.ErrNoRows", err)
	}
	if err := f.svc.Retry(f.ctx, tenant, "md-1", new("camp-gone")); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("retry for a missing campaign: %v, want sql.ErrNoRows", err)
	}
	if err := f.svc.Retry(f.ctx, tenant, "md-busy", nil); !errors.Is(err, assetanalysis.ErrNotRetryable) {
		t.Fatalf("retry for an asset still processing: %v, want ErrNotRetryable", err)
	}
	if len(f.jobs.analyses) != 2 {
		t.Fatalf("rejected retries queued jobs: %+v", f.jobs.analyses)
	}
}

func TestBackfillQueuesMissingLensesInBatches(t *testing.T) {
	f := newFixture(t, nil)
	base := time.Now().Add(-time.Hour)
	for i, id := range []string{"md-1", "pdf-1", "md-done"} {
		typ := models.AssetTypeMarkdown
		if id == "pdf-1" {
			typ = models.AssetTypePDF
		}
		f.seedAsset(t, id, typ, models.AssetStatusReady, "text")
		f.ageAsset(t, id, base.Add(time.Duration(i)*time.Minute))
	}
	f.seedAsset(t, "img-1", models.AssetTypeImage, models.AssetStatusReady, "a picture")
	f.seedAsset(t, "md-busy", models.AssetTypeMarkdown, models.AssetStatusProcessing, "text")
	f.seedCampaign(t, "camp-a", "md-done", "img-1")
	run(t, f, "md-done", nil)
	f.seedSuspendedTenantAsset(t, "t-suspended", "md-frozen")

	n, err := f.svc.Backfill(f.ctx, 2)
	if err != nil || n != 2 {
		t.Fatalf("first tick queued %d, %v; want the batch of 2", n, err)
	}
	n, err = f.svc.Backfill(f.ctx, 2)
	if err != nil || n != 1 {
		t.Fatalf("second tick queued %d, %v; want the remaining 1", n, err)
	}
	n, err = f.svc.Backfill(f.ctx, 2)
	if err != nil || n != 0 {
		t.Fatalf("third tick queued %d, %v; want nothing left", n, err)
	}

	want := []queued{
		{"md-1", "", assetanalysis.ReasonBackfill},
		{"pdf-1", "", assetanalysis.ReasonBackfill},
		{"md-done", "camp-a", assetanalysis.ReasonBackfill},
	}
	if !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want %+v (no image, no processing asset, no suspended tenant)", f.jobs.analyses, want)
	}
	if a := f.lens(t, "pdf-1", nil); a.Status != models.AssetAnalysisStatusPending {
		t.Fatalf("backfilled lens = %s, want pending", a.Status)
	}
}

// ageAsset moves an asset's creation and last edit to at: creation orders
// the backfill, and the backfill passes over an asset edited within the edit
// debounce.
func (f *fixture) ageAsset(t *testing.T, id string, at time.Time) {
	t.Helper()
	if _, err := f.db.NewUpdate().Model((*models.Asset)(nil)).
		Set("created_at = ?", at).Set("updated_at = ?", at).
		Where("id = ?", id).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
}

// seedSuspendedTenantAsset adds a suspended tenant holding one ready note.
func (f *fixture) seedSuspendedTenantAsset(t *testing.T, tenantID, assetID string) {
	t.Helper()
	if _, err := f.db.NewInsert().Model(&models.Tenant{
		ID: tenantID, Name: tenantID, Slug: tenantID, TierID: "tier", Status: models.TenantStatusSuspended,
	}).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	a := &models.Asset{
		ID: assetID, Title: assetID, Content: "text", Status: models.AssetStatusReady, Type: new(models.AssetTypeMarkdown),
		TagIDs: models.StringSlice{}, CreatedBy: "user-1", CreatedAt: now, UpdatedAt: now,
	}
	if _, err := f.db.NewInsert().Model(a).Exec(tenantctx.With(context.Background(), tenantID)); err != nil {
		t.Fatal(err)
	}
}

// A note being written has a debounced analysis queued by its save; the
// backfill leaves it to that job until the note has been quiet as long.
func TestBackfillPassesOverAssetsBeingEdited(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-typing", models.AssetTypeMarkdown, models.AssetStatusReady, "half a thought")
	f.seedAsset(t, "md-quiet", models.AssetTypeMarkdown, models.AssetStatusReady, "a finished note")
	f.ageAsset(t, "md-quiet", time.Now().Add(-editDebounce-time.Minute))
	f.seedCampaign(t, "camp-a", "md-typing")

	if _, err := f.svc.Backfill(f.ctx, 10); err != nil {
		t.Fatal(err)
	}
	want := []queued{{"md-quiet", "", assetanalysis.ReasonBackfill}}
	if !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want only the note quiet for the whole debounce", f.jobs.analyses)
	}
}

func TestBackfillRequeuesStrandedPendingLenses(t *testing.T) {
	f := newFixture(t, nil)
	lenses := map[string]string{}
	for _, id := range []string{"md-stranded", "md-queued", "md-fresh"} {
		f.seedAsset(t, id, models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		row, err := f.repos.Analyses.Ensure(f.ctx, f.db, id, nil)
		if err != nil {
			t.Fatal(err)
		}
		lenses[id] = row.ID
	}
	if _, err := f.db.NewUpdate().Model((*models.AssetAnalysis)(nil)).
		Set("updated_at = ?", time.Now().Add(-time.Hour)).
		Where("asset_id IN (?)", bun.List([]string{"md-stranded", "md-queued"})).Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
	// md-queued's job is stepping on it; md-stranded's never ran.
	if err := f.repos.Analyses.TouchLens(f.ctx, lenses["md-queued"]); err != nil {
		t.Fatal(err)
	}

	if _, err := f.svc.Backfill(f.ctx, 10); err != nil {
		t.Fatal(err)
	}
	want := []queued{{"md-stranded", "", assetanalysis.ReasonBackfill}}
	if !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want only the stale pending lens without a job", f.jobs.analyses)
	}
}
