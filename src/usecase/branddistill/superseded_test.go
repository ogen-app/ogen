package branddistill_test

import (
	"errors"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/usecase/branddistill"
)

// movedTo checks err is a MovedError of kind want naming child, with the
// child run attached.
func movedTo(t *testing.T, err, want error, child string) {
	t.Helper()
	m, ok := errors.AsType[*branddistill.MovedError](err)
	if !ok || !errors.Is(err, want) || m.ChildID != child || m.Child == nil || m.Child.ID != child {
		t.Fatalf("err = %v (%+v), want %v naming %s with the run", err, m, want, child)
	}
	if errors.Is(err, branddistill.ErrNotReady) {
		t.Fatalf("err = %v also reads as not ready", err)
	}
}

// Setup's sequence on prod: an incremental run is ready, its gap questions
// are answered, the refine becomes ready, and setup saves the parent.
func TestCommitOnASupersededRunNamesTheNewerProposal(t *testing.T) {
	f := newFixture(t)
	f.seedAsset(t, "deck", models.AssetStatusReady, deckText)
	run, err := f.svc.Request(f.ctx, branddistill.RequestInput{TenantID: tenant, Incremental: true, AssetIDs: []string{"deck"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Run(f.ctx, tenant, readsOf(t, f, run.ID)[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Compose(f.ctx, tenant, run.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.Run(f.ctx, tenant, run.ID); err != nil {
		t.Fatal(err)
	}
	parent := f.run(t, run.ID)
	if parent.Status != models.BrandDistillStatusReady || len(parent.Proposal.Voices) == 0 {
		t.Fatalf("parent = %s", parent.Status)
	}
	v := parent.Proposal.Voices[0]
	keep := branddistill.CommitInput{TenantID: tenant, RunID: run.ID, Voices: []branddistill.CommitVoice{
		{ProposalID: v.ProposalID, Name: v.Name, Samples: []string{v.Samples[0].Text}},
	}}
	answer := []branddistill.Answer{{QuestionID: "r0_q1", Answer: "Dark-roast fans."}}

	child, err := f.svc.Refine(f.ctx, tenant, run.ID, nil, answer)
	if err != nil {
		t.Fatal(err)
	}
	// While the refine composes, the parent points at it.
	_, err = f.svc.Commit(f.ctx, keep)
	movedTo(t, err, branddistill.ErrInProgress, child.ID)
	_, err = f.svc.Refine(f.ctx, tenant, run.ID, nil, answer)
	movedTo(t, err, branddistill.ErrInProgress, child.ID)

	if err := f.svc.Run(f.ctx, tenant, child.ID); err != nil {
		t.Fatal(err)
	}
	if p := f.run(t, run.ID); p.Status != models.BrandDistillStatusSuperseded {
		t.Fatalf("parent after its refine = %s", p.Status)
	}
	_, err = f.svc.Commit(f.ctx, keep)
	movedTo(t, err, branddistill.ErrSuperseded, child.ID)
	if m, _ := errors.AsType[*branddistill.MovedError](err); m.Child.Status != models.BrandDistillStatusReady {
		t.Fatalf("the newer run = %s, want ready", m.Child.Status)
	}
	_, err = f.svc.Refine(f.ctx, tenant, run.ID, nil, answer)
	movedTo(t, err, branddistill.ErrSuperseded, child.ID)

	// The newer proposal is the one that saves.
	keep.RunID = child.ID
	if res, err := f.svc.Commit(f.ctx, keep); err != nil || res.Run.Status != models.BrandDistillStatusCommitted {
		t.Fatalf("committing the newer run: %v", err)
	}
}

func TestRunsWithNoProposalSayWhy(t *testing.T) {
	f := newFixture(t)
	for _, status := range []models.BrandDistillStatus{
		models.BrandDistillStatusComposing, models.BrandDistillStatusDiscarded,
		models.BrandDistillStatusExpired, models.BrandDistillStatusFailed,
	} {
		t.Run(string(status), func(t *testing.T) {
			run := &models.BrandDistillRun{Status: status}
			if err := f.repos.Runs.Create(f.ctx, f.db, run); err != nil {
				t.Fatal(err)
			}
			if err := f.repos.Runs.Save(f.ctx, f.db, run, "status"); err != nil {
				t.Fatal(err)
			}
			_, cerr := f.svc.Commit(f.ctx, branddistill.CommitInput{TenantID: tenant, RunID: run.ID, Facts: []branddistill.CommitFact{{ProposalID: "f1"}}})
			_, rerr := f.svc.Refine(f.ctx, tenant, run.ID, nil, []branddistill.Answer{{QuestionID: "q", Answer: "a"}})
			for _, err := range []error{cerr, rerr} {
				nr, ok := errors.AsType[*branddistill.NotReadyError](err)
				if !ok || nr.Status != status || !errors.Is(err, branddistill.ErrNotReady) {
					t.Fatalf("err = %v, want not ready in %s", err, status)
				}
				if err.Error() == branddistill.ErrNotReady.Error() {
					t.Fatalf("%s says only %q", status, err)
				}
			}
		})
	}
}
