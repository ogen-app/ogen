package post_assistant

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/firebase/genkit/go/genkit"

	"github.com/ogen-app/ogen/src/domain/modelconfig"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/viewcontext"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/fakemodel"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/usecase/viewresolve"
)

// answerable is offers stored in memory that can be answered.
type answerable struct {
	repository.AssistantProposalRepository
	mu   sync.Mutex
	rows []*models.AssistantProposal
}

func (m *answerable) Create(_ context.Context, p *models.AssistantProposal) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p.Status = models.ProposalPending
	m.rows = append(m.rows, p)
	return nil
}

func (m *answerable) ListOpen(context.Context, models.AssistantScopeKind, string, time.Time) ([]models.AssistantProposal, error) {
	return nil, nil
}

func (m *answerable) GetByID(_ context.Context, id string) (*models.AssistantProposal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.rows {
		if p.ID == id {
			cp := *p
			return &cp, nil
		}
	}
	return nil, sql.ErrNoRows
}

func (m *answerable) Replacement(context.Context, string, time.Time) (string, error) { return "", nil }

func (m *answerable) Resolve(_ context.Context, id string, status models.AssistantProposalStatus, _, _ string, _ time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.rows {
		if p.ID == id && p.Status == models.ProposalPending {
			p.Status = status
			return true, nil
		}
	}
	return false, nil
}

func (m *answerable) Reopen(context.Context, string) (bool, error) { return true, nil }

func (m *answerable) SetOutcome(context.Context, string, *models.ProposalOutcome) error { return nil }

// setTurns runs turns on post postID with the fixture's services, the
// orchestrator answering as model does.
type setTurns struct {
	a      *assistant.Assistant
	view   *viewresolve.Resolved
	offers *answerable
	ctx    context.Context
}

func newSetTurns(t *testing.T, f *setFixture, postID string, orchestrator ...fakemodel.Turn) *setTurns {
	t.Helper()
	g := genkit.Init(t.Context())
	pk, err := NewPack(g, f.config(), f.repos())
	if err != nil {
		t.Fatal(err)
	}
	offers := &answerable{}
	a, err := assistant.Init(g, assistant.FlowConfig{}, assistant.Repos{Messages: &memMessages{}, Proposals: offers}, pk)
	if err != nil {
		t.Fatal(err)
	}
	v, err := viewcontext.Parse([]byte(`{"version":1,"screen":"post","scope":{"kind":"post","id":"` + postID + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	fakemodel.Route(t.Context(), fakemodel.Define(g, "orchestrator", orchestrator...), fakemodel.Slot{Flow: modelconfig.FlowAssistant, Slot: modelconfig.SlotOrchestrator})
	return &setTurns{a: a, view: &viewresolve.Resolved{View: v}, offers: offers, ctx: context.WithValue(t.Context(), logging.UserIDKey, "u1")}
}

// events records a turn's events by kind.
type events struct {
	mu    sync.Mutex
	kinds []assistant.SSEEventKind
}

func (e *events) on(k assistant.SSEEventKind, _ any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.kinds = append(e.kinds, k)
}

func (e *events) count(k SSEEventKind) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, got := range e.kinds {
		if got == assistant.SSEEventKind(k) {
			n++
		}
	}
	return n
}

// "Carry this over" offers the change; nothing is saved until the user
// confirms, then each adaptation is saved and the turn says so.
func TestPack_CarryOverThenConfirm(t *testing.T) {
	f := carryFixture()
	f.versions.rows = []models.PostVersion{{ID: "v8", PostID: "o", Content: "Ships Thursday."}}
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "carryOverEdits", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"The X post gets the new day; Threads is scheduled, so it stays.","action":"answered"}`))

	var ev events
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "Carry this change over to the others", View: turns.view}, ev.on)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := resp.Results[PackName].(*PostAssistantResponse)
	if r == nil || r.Action != "" || r.CarryOverPlan == nil || len(r.CarryOverPlan.Items) != 1 {
		t.Fatalf("result = %+v", r)
	}
	if len(resp.Proposals) != 1 || resp.Proposals[0].Tool != "applyCarryOver" || len(f.drift.applied) != 0 {
		t.Fatalf("proposals %+v, applied %v", resp.Proposals, f.drift.applied)
	}
	if ev.count(SSEEventCarryOverPlanStarted) != 1 || ev.count(SSEEventCarryOverPlanDone) != 1 {
		t.Errorf("events = %v", ev.kinds)
	}

	var confirm events
	resp, err = turns.a.Answer(turns.ctx, assistant.AnswerRequest{ProposalID: resp.Proposals[0].ID, Confirm: true}, confirm.on)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.drift.applied, []string{"a"}) {
		t.Fatalf("applied = %v", f.drift.applied)
	}
	r, _ = resp.Results[PackName].(*PostAssistantResponse)
	if r == nil || r.Action != actionCarriedOver || r.CarriedOver == nil || r.CarriedOver.Saved[0].VersionNumber != 4 {
		t.Fatalf("result = %+v", r)
	}
	if confirm.count(SSEEventCarryOverStarted) != 1 || confirm.count(SSEEventCarryOverComplete) != 1 {
		t.Errorf("events = %v", confirm.kinds)
	}
}

// A confirm after the adaptation was edited saves nothing and offers what
// still holds.
func TestPack_CarryOverConfirmAfterAnEdit(t *testing.T) {
	f := carryFixture()
	f.versions.rows = []models.PostVersion{{ID: "v8", PostID: "o", Content: "Ships Thursday."}}
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "carryOverEdits", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"Offered.","action":"answered"}`))
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "Carry this over", View: turns.view}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.posts.posts["a"].Content = "Edited by hand."
	resp, err = turns.a.Answer(turns.ctx, assistant.AnswerRequest{ProposalID: resp.Proposals[0].ID, Confirm: true}, nil)
	if err != nil || len(f.drift.applied) != 0 || !strings.Contains(fmt.Sprint(resp.Result), "was edited since the change was written") {
		t.Fatalf("err %v, applied %v, result %v", err, f.drift.applied, resp.Result)
	}
}

// A confirm after one of two adaptations was edited offers the other afresh,
// its card repeating the first card's kept rows with the edited one among
// them.
func TestPack_CarryOverOfferedAfreshKeepsKeptRows(t *testing.T) {
	f := carryFixture()
	f.posts.behind["in"] = true
	f.drift.content["in"] = "Ships Thursday on Pinterest."
	f.versions.rows = []models.PostVersion{{ID: "v8", PostID: "o", Content: "Ships Thursday."}}
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "carryOverEdits", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"Offered.","action":"answered"}`))
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "Carry this over", View: turns.view}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.posts.posts["a"].Content = "Edited by hand."
	resp, err = turns.a.Answer(turns.ctx, assistant.AnswerRequest{ProposalID: resp.Proposals[0].ID, Confirm: true}, nil)
	if err != nil || len(f.drift.applied) != 0 || len(resp.Proposals) != 1 {
		t.Fatalf("err %v, applied %v, proposals %+v", err, f.drift.applied, resp.Proposals)
	}
	card := resp.Proposals[0].Card
	var rows []string
	for _, r := range card.Rows {
		if r.Skip != nil {
			rows = append(rows, r.Skip.PostID+":"+r.Skip.Code)
		} else {
			rows = append(rows, r.Label)
		}
	}
	if !slices.Equal(rows, []string{"in", "s:" + carrySkipScheduled, "p:" + carrySkipPublished, "a:" + carrySkipEdited}) {
		t.Errorf("fresh card rows = %v", rows)
	}
}

// "Adapt this to all my other platforms" offers the drafts; confirming
// creates exactly them with no writing, and the turn says so.
func TestPack_AdaptThenConfirm(t *testing.T) {
	f := adaptFixture()
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "adaptPost", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"Three drafts are ready to create.","action":"answered"}`))

	var ev events
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "Adapt this to all my other platforms", View: turns.view}, ev.on)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := resp.Results[PackName].(*PostAssistantResponse)
	if r == nil || r.Action != "" || r.AdaptPlan == nil || len(r.AdaptPlan.Targets) != 3 || len(resp.Proposals) != 1 {
		t.Fatalf("result %+v, proposals %+v", r, resp.Proposals)
	}
	if ev.count(SSEEventAdaptDraftWritten) != 3 || ev.count(SSEEventAdaptPlanComplete) != 1 {
		t.Errorf("events = %v", ev.kinds)
	}
	if got := turns.offers.rows[0].Args["postId"]; got != "o" {
		t.Errorf("the offer isn't bound to its post: %v", turns.offers.rows[0].Args)
	}

	var confirm events
	resp, err = turns.a.Answer(turns.ctx, assistant.AnswerRequest{ProposalID: resp.Proposals[0].ID, Confirm: true}, confirm.on)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.adapt.calls) != 2 || len(f.adapt.calls[1].in.Drafts) != 3 || f.adapt.calls[1].in.DryRun {
		t.Fatalf("adapt calls = %+v", f.adapt.calls)
	}
	r, _ = resp.Results[PackName].(*PostAssistantResponse)
	if r == nil || r.Action != actionAdapted || len(r.Adaptations.Posts) != 3 {
		t.Fatalf("result = %+v", r)
	}
	if confirm.count(SSEEventAdaptDraftCreated) != 3 || confirm.count(SSEEventAdaptComplete) != 1 || confirm.count(SSEEventAdaptStarted) != 1 {
		t.Errorf("events = %v", confirm.kinds)
	}
}

// A confirm after the original's text changed creates nothing and says why.
func TestPack_AdaptConfirmAfterTheOriginalChanged(t *testing.T) {
	f := adaptFixture()
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "adaptPost", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"Offered.","action":"answered"}`))
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "Adapt this everywhere", View: turns.view}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f.posts.posts["o"].Content = "A new launch."
	resp, err = turns.a.Answer(turns.ctx, assistant.AnswerRequest{ProposalID: resp.Proposals[0].ID, Confirm: true}, nil)
	if err != nil || len(f.adapt.calls) != 1 || !strings.Contains(fmt.Sprint(resp.Result), "the original changed since these were written") {
		t.Fatalf("err %v, adapt calls %d, result %v", err, len(f.adapt.calls), resp.Result)
	}
}

// A stats read answers in the turn's results and announces nothing.
func TestPack_PieceStatsIsARead(t *testing.T) {
	f := carryFixture()
	turns := newSetTurns(t, f, "o",
		fakemodel.Tools(fakemodel.Call{Name: "getPieceStats", Input: map[string]any{}}),
		fakemodel.Answer(`{"explanation":"X did best.","action":"answered"}`))
	resp, err := turns.a.Run(turns.ctx, assistant.Request{Instruction: "How did this do everywhere?", View: turns.view}, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, _ := resp.Results[PackName].(*PostAssistantResponse)
	if r == nil || r.Action != "" || r.PieceStats == nil || *r.PieceStats.PieceID != "pc1" {
		t.Fatalf("result = %+v", r)
	}
}
