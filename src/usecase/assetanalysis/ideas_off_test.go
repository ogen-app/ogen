package assetanalysis_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/asset_analysis"
	"github.com/ogen-app/ogen/src/usecase/assetanalysis"
)

// setIdeasOff saves a seeded asset's ideas switch.
func (f *fixture) setIdeasOff(t *testing.T, id string, off bool) {
	t.Helper()
	if _, err := f.db.NewUpdate().Model((*models.Asset)(nil)).
		Set("ideas_off = ?", off).
		Where("id = ?", id).
		Exec(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func assertSkippedIdeasOff(t *testing.T, lens *models.AssetAnalysis) {
	t.Helper()
	if lens.Status != models.AssetAnalysisStatusSkipped || lens.FailureCode != models.AnalysisCodeIdeasOff || lens.FailureReason == "" {
		t.Fatalf("lens = %s/%s %q, want skipped/ideas_off with a reason", lens.Status, lens.FailureCode, lens.FailureReason)
	}
}

func TestIdeasOffSkipsEveryLensOnIngest(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "deck", models.AssetTypePDF, models.AssetStatusReady, "")
	f.setIdeasOff(t, "deck", true)
	f.seedCampaign(t, "camp-a", "deck")

	f.svc.ScheduleAsset(f.ctx, tenant, "deck")

	if len(f.jobs.analyses) != 0 {
		t.Fatalf("queued = %+v, want nothing", f.jobs.analyses)
	}
	assertSkippedIdeasOff(t, f.lens(t, "deck", nil))
	assertSkippedIdeasOff(t, f.lens(t, "deck", new("camp-a")))
}

func TestIdeasOffOutranksBrandSource(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "deck", models.AssetTypePDF, models.AssetStatusReady, "")
	f.markBrandSource(t, "deck")
	f.setIdeasOff(t, "deck", true)
	f.seedCampaign(t, "camp-a", "deck")

	f.svc.ScheduleAsset(f.ctx, tenant, "deck")

	if len(f.jobs.analyses) != 0 {
		t.Fatalf("queued = %+v; a brand source with ideas off runs no campaign lens either", f.jobs.analyses)
	}
	assertSkippedIdeasOff(t, f.lens(t, "deck", nil))
	assertSkippedIdeasOff(t, f.lens(t, "deck", new("camp-a")))
}

func TestIdeasOffSkipsANoteEdit(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "note", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.setIdeasOff(t, "note", true)

	f.svc.ScheduleEdited(f.ctx, tenant, "note")

	if len(f.jobs.analyses) != 0 {
		t.Fatalf("queued = %+v, want nothing", f.jobs.analyses)
	}
	assertSkippedIdeasOff(t, f.lens(t, "note", nil))
}

func TestIdeasOffSkipsTheLensOfAnAttachedAsset(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.setIdeasOff(t, "md-1", true)
	f.seedCampaign(t, "camp-a", "md-1", "md-2")

	f.svc.ScheduleAttached(f.ctx, tenant, "camp-a", []string{"md-1", "md-2"})

	if want := []queued{{"md-2", "camp-a", assetanalysis.ReasonAttached}}; !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want %+v", f.jobs.analyses, want)
	}
	assertSkippedIdeasOff(t, f.lens(t, "md-1", new("camp-a")))
}

func TestIdeasOffStopsAQueuedRun(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	run(t, f, "md-2", nil)
	f.setIdeasOff(t, "md-1", true)
	f.setIdeasOff(t, "md-2", true)
	calls := len(f.stub.reqs)

	run(t, f, "md-1", nil)
	run(t, f, "md-2", nil)

	if len(f.stub.reqs) != calls {
		t.Fatalf("model called %d times, want none", len(f.stub.reqs)-calls)
	}
	assertSkippedIdeasOff(t, f.lens(t, "md-1", nil))
	if lens := f.lens(t, "md-2", nil); lens.Status != models.AssetAnalysisStatusReady {
		t.Fatalf("ready lens = %s; it keeps its reading", lens.Status)
	}
	if got := f.ideaTitles(t, "md-2"); len(got) != 2 {
		t.Fatalf("ideas = %v; the ideas already made stay", got)
	}
}

func TestIdeasTurnedOffDuringARunWritesNoIdeas(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	reply := answer("Idea one")
	f.stub.reply = func(req asset_analysis.AnalyzeRequest) (*asset_analysis.AnalyzeResponse, error) {
		f.setIdeasOff(t, "md-1", true)
		return reply(req)
	}

	run(t, f, "md-1", nil)

	assertSkippedIdeasOff(t, f.lens(t, "md-1", nil))
	if got := f.ideaTitles(t, "md-1"); len(got) != 0 {
		t.Fatalf("ideas = %v, want none", got)
	}
}

func TestSwitchIdeas(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	f.seedCampaign(t, "camp-a", "md-1")
	run(t, f, "md-1", nil)
	f.svc.ScheduleAttached(f.ctx, tenant, "camp-a", []string{"md-1"})
	f.jobs.analyses = nil

	f.setIdeasOff(t, "md-1", true)
	f.svc.SwitchIdeas(f.ctx, tenant, "md-1", true)

	if lens := f.lens(t, "md-1", nil); lens.Status != models.AssetAnalysisStatusReady {
		t.Fatalf("ready workspace lens = %s; it keeps its reading", lens.Status)
	}
	assertSkippedIdeasOff(t, f.lens(t, "md-1", new("camp-a")))
	if got := f.ideaTitles(t, "md-1"); len(got) != 2 {
		t.Fatalf("ideas = %v; the ideas already made stay", got)
	}
	if len(f.jobs.analyses) != 0 {
		t.Fatalf("queued = %+v, want nothing", f.jobs.analyses)
	}

	t.Run("turning them back on queues the lenses again", func(t *testing.T) {
		f.setIdeasOff(t, "md-1", false)
		f.svc.SwitchIdeas(f.ctx, tenant, "md-1", false)

		if lens := f.lens(t, "md-1", new("camp-a")); lens.Status != models.AssetAnalysisStatusPending || lens.FailureCode != "" {
			t.Fatalf("campaign lens = %s/%s, want pending", lens.Status, lens.FailureCode)
		}
		want := []queued{
			{"md-1", "", assetanalysis.ReasonIngested},
			{"md-1", "camp-a", assetanalysis.ReasonIngested},
		}
		if !slices.Equal(f.jobs.analyses, want) {
			t.Fatalf("queued = %+v, want %+v", f.jobs.analyses, want)
		}
		run(t, f, "md-1", new("camp-a"))
		if lens := f.lens(t, "md-1", new("camp-a")); lens.Status != models.AssetAnalysisStatusReady {
			t.Fatalf("campaign lens = %s after its run", lens.Status)
		}
	})
}

// A switch handled late — an off whose on came after it, or the reverse —
// must not undo what the later one did: the lens follows the saved switch.
func TestSwitchIdeasActsOnTheSavedSwitch(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	f.svc.ScheduleAsset(f.ctx, tenant, "md-1")

	// Ideas are on (a later on was saved), and the old off arrives.
	f.svc.SwitchIdeas(f.ctx, tenant, "md-1", true)
	if lens := f.lens(t, "md-1", nil); lens.Status != models.AssetAnalysisStatusPending {
		t.Fatalf("lens = %s/%s after a stale off; want it left pending", lens.Status, lens.FailureCode)
	}

	t.Run("a stale on leaves a lens skipped while ideas are off", func(t *testing.T) {
		f.setIdeasOff(t, "md-1", true)
		f.svc.SwitchIdeas(f.ctx, tenant, "md-1", true)
		assertSkippedIdeasOff(t, f.lens(t, "md-1", nil))
		f.jobs.analyses = nil

		// Ideas are off again (a later off was saved), and the old on arrives.
		f.svc.SwitchIdeas(f.ctx, tenant, "md-1", false)
		assertSkippedIdeasOff(t, f.lens(t, "md-1", nil))
		if len(f.jobs.analyses) != 0 {
			t.Fatalf("queued = %+v, want nothing", f.jobs.analyses)
		}
	})
}

func TestIdeasOffRefusesRetryAndDistill(t *testing.T) {
	f := newFixture(t, nil)
	withDistiller(f, distilled("More A"))
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	run(t, f, "md-1", nil)
	f.setIdeasOff(t, "md-1", true)

	if err := f.svc.Retry(f.ctx, tenant, "md-1", nil); !errors.Is(err, assetanalysis.ErrIdeasOff) {
		t.Fatalf("retry err = %v, want ErrIdeasOff", err)
	}
	_, err := f.svc.RequestDistill(f.ctx, assetanalysis.DistillInput{TenantID: tenant, AssetID: "md-1", UserID: new("user-1")})
	if !errors.Is(err, assetanalysis.ErrIdeasOff) {
		t.Fatalf("distill err = %v, want ErrIdeasOff", err)
	}
	if len(f.jobs.analyses) != 0 || len(f.jobs.distills) != 0 {
		t.Fatalf("queued analyses %+v, distills %v; want none", f.jobs.analyses, f.jobs.distills)
	}

	t.Run("an asset never read says ideas are off, not that it isn't analysed", func(t *testing.T) {
		f.seedAsset(t, "md-2", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
		f.setIdeasOff(t, "md-2", true)
		f.svc.ScheduleAsset(f.ctx, tenant, "md-2")
		_, err := f.svc.RequestDistill(f.ctx, assetanalysis.DistillInput{TenantID: tenant, AssetID: "md-2", UserID: new("user-1")})
		if !errors.Is(err, assetanalysis.ErrIdeasOff) {
			t.Fatalf("distill err = %v, want ErrIdeasOff", err)
		}
	})
}

func TestIdeasOffSkipsAQueuedDistill(t *testing.T) {
	f := newFixture(t, nil)
	d := withDistiller(f, distilled("More A"))
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	run(t, f, "md-1", nil)
	r := f.requestDistill(t, "md-1", nil, "", 3)
	f.setIdeasOff(t, "md-1", true)

	if err := f.svc.Distill(f.ctx, tenant, r.ID); err != nil {
		t.Fatal(err)
	}

	if len(d.reqs) != 0 {
		t.Fatalf("distiller called %d times, want none", len(d.reqs))
	}
	if got := f.distillRun(t, r.ID); got.Status != models.IdeaDistillStatusSkipped || got.FailureCode != models.AnalysisCodeIdeasOff {
		t.Fatalf("run = %s/%s, want skipped/ideas_off", got.Status, got.FailureCode)
	}
}

func TestIdeasTurnedOffDuringADistillWritesNoIdeas(t *testing.T) {
	f := newFixture(t, nil)
	reply := distilled("More A")
	withDistiller(f, func(req asset_analysis.DistillRequest) (*asset_analysis.DistillResponse, error) {
		f.setIdeasOff(t, "md-1", true)
		return reply(req)
	})
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "First paragraph.")
	run(t, f, "md-1", nil)
	r := f.requestDistill(t, "md-1", nil, "", 3)

	if err := f.svc.Distill(f.ctx, tenant, r.ID); err != nil {
		t.Fatal(err)
	}

	if got := f.distillRun(t, r.ID); got.Status != models.IdeaDistillStatusSkipped || got.FailureCode != models.AnalysisCodeIdeasOff {
		t.Fatalf("run = %s/%s, want skipped/ideas_off", got.Status, got.FailureCode)
	}
	if got := f.ideaTitles(t, "md-1"); slices.Contains(got, "More A") {
		t.Fatalf("ideas = %v; the distilled idea must not be written", got)
	}
}

func TestBackfillPassesOverIdeasOff(t *testing.T) {
	f := newFixture(t, nil)
	f.seedAsset(t, "deck", models.AssetTypePDF, models.AssetStatusReady, "")
	f.setIdeasOff(t, "deck", true)
	f.seedAsset(t, "md-1", models.AssetTypeMarkdown, models.AssetStatusReady, "text")
	f.seedCampaign(t, "camp-a", "deck")
	for _, id := range []string{"deck", "md-1"} {
		f.ageAsset(t, id, time.Now().Add(-time.Hour))
	}

	if _, err := f.svc.Backfill(f.ctx, 10); err != nil {
		t.Fatal(err)
	}
	if want := []queued{{"md-1", "", assetanalysis.ReasonBackfill}}; !slices.Equal(f.jobs.analyses, want) {
		t.Fatalf("queued = %+v, want %+v", f.jobs.analyses, want)
	}
}
