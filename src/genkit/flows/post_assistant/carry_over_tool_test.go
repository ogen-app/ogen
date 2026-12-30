package post_assistant

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
)

// carryFixture is an original on LinkedIn with a draft behind it on X, a
// scheduled one behind it on Threads, a published one, and one in step.
func carryFixture() *setFixture {
	f := newSetFixture()
	f.post("o", "pLI", "li1", models.PostStatusDraft, "Ships Thursday.")
	f.post("a", "pX", "x1", models.PostStatusDraft, "Ships Tuesday on X.")
	f.post("s", "pTH", "th1", models.PostStatusScheduled, "Ships Tuesday on Threads.")
	f.post("p", "pTH", "", models.PostStatusPublished, "Shipped.")
	f.post("in", "pPI", "", models.PostStatusDraft, "Ships Thursday on Pinterest.")
	f.link("o", "a", "s", "p", "in")
	f.posts.behind["a"], f.posts.behind["s"] = true, true
	f.drift.content["a"] = "Ships Thursday on X."
	return f
}

// Every adaptation behind the original gets the change written in and
// offered, each with its diff; published and scheduled ones are skipped,
// and nothing is saved.
func TestCarryOverEdits_OffersTheBehindOnes(t *testing.T) {
	f := carryFixture()
	plan, err := toolCarryOverEdits(f.ctx(t, "o"), CarryOverEditsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.drift.carried, []string{"a"}) || len(f.drift.applied) != 0 {
		t.Fatalf("carried %v, applied %v", f.drift.carried, f.drift.applied)
	}
	if len(plan.Items) != 1 || plan.Items[0].PostID != "a" || plan.ToVersionID != "v8" || plan.OriginalPostID != "o" {
		t.Fatalf("plan = %+v", plan)
	}
	it := plan.Items[0]
	if it.AccountName != "@acme" || len(it.Lines) != 1 || it.Lines[0].Before[0] != "Ships Tuesday on X." || it.Lines[0].After[0] != "Ships Thursday on X." {
		t.Errorf("item = %+v", it)
	}
	if !slices.Equal(plan.Skipped, []CarrySkip{
		{PostID: "s", PlatformID: "pTH", SocialAccountID: "th1", Reason: carrySkipScheduled},
		{PostID: "p", PlatformID: "pTH", Reason: carrySkipPublished},
	}) {
		t.Errorf("skipped = %+v", plan.Skipped)
	}
	if len(f.offers.rows) != 1 || plan.ProposalID != "prop_1" {
		t.Fatalf("offers = %+v", f.offers.rows)
	}
	offer := f.offers.rows[0]
	args := offer.Args.(ApplyCarryOverInput)
	if offer.Tool != "applyCarryOver" || args.PostID != "o" || len(args.Items) != 1 || args.Items[0].BaseDigest != piece.TextDigest("Ships Tuesday on X.") || args.Items[0].ToVersionID != "v8" {
		t.Fatalf("offer = %+v", offer)
	}
	card := offer.Card
	if card.Action != assistantkit.CardActionCarryOver || card.Count != 1 || card.Rows[0].Kind != assistantkit.CardRowCarry || card.Rows[0].Carry.PostID != "a" {
		t.Fatalf("card = %+v", card)
	}
	kept := card.Rows[1:]
	if len(kept) != 2 || kept[0].Kind != assistantkit.CardRowKept || kept[0].Skip.Code != carrySkipScheduled || kept[1].Skip.Code != carrySkipPublished {
		t.Errorf("kept rows = %+v", kept)
	}
	if !slices.Equal(args.Skipped, plan.Skipped) || len(args.Failed) != 0 {
		t.Errorf("the offer doesn't carry its kept rows: %+v, %+v", args.Skipped, args.Failed)
	}
	if n := len(f.events[SSEEventCarryOverPlanStarted]); n != 1 {
		t.Errorf("plan started %d times", n)
	}
	if s := stepOfOutput(t, plan); s == nil || *s != (assistantkit.Step{Posts: 1}) {
		t.Errorf("step = %+v, want 1 post", s)
	}
}

// stepOfOutput is the step the runner lifts from out, read as it reads a
// tool's JSON output.
func stepOfOutput(t *testing.T, out any) *assistantkit.Step {
	t.Helper()
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return assistantkit.StepOf(m)
}

// A post named that is in step, the original or gone is said so; a write
// that fails is listed, and the turn goes on.
func TestCarryOverEdits_NamedAndFailed(t *testing.T) {
	f := carryFixture()
	f.posts.behind["in"] = true
	f.drift.errs["in"] = errors.New("model down")
	plan, err := toolCarryOverEdits(f.ctx(t, "a"), CarryOverEditsInput{PostIDs: []string{"a", "in", "o", "gone"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].PostID != "a" {
		t.Fatalf("items = %+v", plan.Items)
	}
	if !slices.Equal(plan.Failed, []CarryFailure{{PostID: "in", Code: carryFailOther}}) {
		t.Errorf("failed = %+v", plan.Failed)
	}
	if !slices.Equal(plan.Skipped, []CarrySkip{{PostID: "o", Reason: carrySkipInStep}, {PostID: "gone", Reason: carrySkipRemoved}}) {
		t.Errorf("skipped = %+v", plan.Skipped)
	}
	if rows := f.offers.rows[0].Card.Rows; rows[len(rows)-1].Skip == nil || rows[len(rows)-1].Skip.Code != carryFailOther {
		t.Errorf("a failed write isn't on the card: %+v", rows)
	}
}

// The drift service's answers map to skips and failures.
func TestCarryOverEdits_ErrorsMapToReasons(t *testing.T) {
	for err, want := range map[error]string{
		drift.ErrScheduled:            carrySkipScheduled,
		drift.ErrNotBehind:            carrySkipInStep,
		drift.ErrNotInPiece:           carrySkipRemoved,
		drift.ErrVersionNotOfOriginal: carrySkipRemoved,
	} {
		if got, ok := carrySkipOf(err); !ok || got != want {
			t.Errorf("%v: %q", err, got)
		}
	}
	if got := carryFailureOf(errors.Join(drift.ErrWriterFailed, errors.New("x"))); got != carryFailWriter {
		t.Errorf("writer failure = %q", got)
	}
	if got := carryFailureOf(&usage.LimitExceededError{}); got != carryFailUsage {
		t.Errorf("spending limit = %q", got)
	}
}

// A spending limit that stops every write is a refusal the client words,
// not an error that ends the turn.
func TestCarryOverEdits_SpendingLimit(t *testing.T) {
	f := carryFixture()
	f.drift.errs["a"] = errors.Join(drift.ErrWriterFailed, &usage.LimitExceededError{})
	_, err := toolCarryOverEdits(f.ctx(t, "o"), CarryOverEditsInput{})
	if r, ok := errors.AsType[*assistantkit.Refusal](err); !ok || r.Code != carryFailUsage {
		t.Fatalf("err = %v", err)
	}
	if len(f.offers.rows) != 0 {
		t.Errorf("offered %+v", f.offers.rows)
	}
}

// Nothing behind: a refusal saying why.
func TestCarryOverEdits_NothingBehind(t *testing.T) {
	f := carryFixture()
	f.posts.behind = map[string]bool{}
	_, err := toolCarryOverEdits(f.ctx(t, "o"), CarryOverEditsInput{})
	if r, ok := errors.AsType[*assistantkit.Refusal](err); !ok || r.Code != "nothing_behind" {
		t.Fatalf("err = %v", err)
	}
}

// A confirm drops what changed since the offer and offers the rest afresh.
func TestCarryStillHolds(t *testing.T) {
	f := carryFixture()
	f.post("b", "pTH", "", models.PostStatusDraft, "Ships Tuesday on Threads too.")
	f.link("o", "a", "s", "p", "in", "b")
	f.versions.rows = []models.PostVersion{{ID: "v8", PostID: "o", Content: "Ships Thursday."}}
	in := ApplyCarryOverInput{PostID: "o", Items: []CarryItem{
		{PostID: "a", Content: "x", ToVersionID: "v8", BaseDigest: piece.TextDigest("Ships Tuesday on X.")},
		{PostID: "b", Content: "y", ToVersionID: "v8", BaseDigest: piece.TextDigest("an older text")},
		{PostID: "s", Content: "z", ToVersionID: "v8", BaseDigest: piece.TextDigest("Ships Tuesday on Threads.")},
	}}
	fresh, changes, err := carryStillHolds(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Items) != 1 || fresh.Items[0].PostID != "a" || len(changes) != 2 {
		t.Fatalf("fresh %+v, changes %+v", fresh, changes)
	}
	if changes[1].Code != assistantkit.ChangeScheduled {
		t.Errorf("changes = %+v", changes)
	}

	// The original changed again: nothing holds.
	f.posts.posts["o"].Content = "Ships Friday."
	if _, _, err := carryStillHolds(f.ctx(t, "o"), ApplyCarryOverInput{PostID: "o", Items: in.Items[:1]}); err == nil {
		t.Fatal("an offer on an older original holds")
	}
}

// A card made afresh repeats the offer's kept rows still true: an item
// dropped is a skip of its own; a skip that no longer holds is dropped, one
// whose adaptation moved on says so now; a failure stays unless its
// adaptation is gone.
func TestCarryStillHolds_KeptRows(t *testing.T) {
	f := carryFixture()
	f.post("b", "pTH", "", models.PostStatusDraft, "Ships Tuesday on Threads too.")
	f.post("c", "pLI", "", models.PostStatusDraft, "Ships Tuesday on LinkedIn.")
	f.link("o", "a", "s", "p", "in", "b", "c")
	f.posts.behind["c"], f.posts.behind["in"] = true, true
	f.posts.posts["p"].Status = models.PostStatusDraft
	f.versions.rows = []models.PostVersion{{ID: "v8", PostID: "o", Content: "Ships Thursday."}}
	in := ApplyCarryOverInput{PostID: "o",
		Items: []CarryItem{
			{PostID: "a", Content: "x", ToVersionID: "v8", BaseDigest: piece.TextDigest("Ships Tuesday on X.")},
			{PostID: "b", Content: "y", ToVersionID: "v8", BaseDigest: piece.TextDigest("an older text")},
		},
		Skipped: []CarrySkip{
			{PostID: "s", PlatformID: "pTH", SocialAccountID: "th1", Reason: carrySkipScheduled},
			{PostID: "p", PlatformID: "pTH", Reason: carrySkipPublished},
			{PostID: "in", PlatformID: "pPI", Reason: carrySkipEdited},
		},
		Failed: []CarryFailure{{PostID: "c", Code: carryFailWriter}, {PostID: "gone", Code: carryFailOther}},
	}
	ctx := f.ctx(t, "o")
	fresh, _, err := carryStillHolds(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Items) != 1 || fresh.Items[0].PostID != "a" {
		t.Fatalf("items = %+v", fresh.Items)
	}
	// p is a draft in step now, no longer published.
	if !slices.Equal(fresh.Skipped, []CarrySkip{
		{PostID: "s", PlatformID: "pTH", SocialAccountID: "th1", Reason: carrySkipScheduled},
		{PostID: "p", PlatformID: "pTH", Reason: carrySkipInStep},
		{PostID: "in", PlatformID: "pPI", Reason: carrySkipEdited},
		{PostID: "gone", Reason: carrySkipRemoved},
		{PostID: "b", PlatformID: "pTH", Reason: carrySkipEdited},
	}) {
		t.Errorf("skipped = %+v", fresh.Skipped)
	}
	if !slices.Equal(fresh.Failed, []CarryFailure{{PostID: "c", Code: carryFailWriter}}) {
		t.Errorf("failed = %+v", fresh.Failed)
	}
	card := carryGate.Card(ctx, fresh)
	var kept []string
	for _, r := range card.Rows[1:] {
		kept = append(kept, r.Skip.PostID+":"+r.Skip.Code)
	}
	if !slices.Equal(kept, []string{"s:" + carrySkipScheduled, "p:" + carrySkipInStep, "in:" + carrySkipEdited,
		"gone:" + carrySkipRemoved, "b:" + carrySkipEdited, "c:" + carryFailWriter}) {
		t.Errorf("fresh card's kept rows = %v", kept)
	}

	// A skip whose adaptation is now behind, as a draft, no longer holds.
	f.posts.behind["p"] = true
	fresh, _, err = carryStillHolds(ctx, in)
	if err != nil || slices.ContainsFunc(fresh.Skipped, func(s CarrySkip) bool { return s.PostID == "p" }) {
		t.Fatalf("skipped %+v, err %v", fresh.Skipped, err)
	}

	// Nothing changed: the offer stands as it was, kept rows and all.
	same, changes, err := carryStillHolds(ctx, ApplyCarryOverInput{PostID: "o", Items: in.Items[:1], Skipped: in.Skipped, Failed: in.Failed})
	if err != nil || len(changes) != 0 || !slices.Equal(same.Skipped, in.Skipped) || !slices.Equal(same.Failed, in.Failed) {
		t.Fatalf("same %+v, changes %+v, err %v", same, changes, err)
	}
}

// A save says what it saved, left alone and couldn't save, each undone one
// by its code; only the failed ones are offered again.
func TestApplyCarryOver(t *testing.T) {
	f := carryFixture()
	f.drift.applyErrs["s"] = drift.ErrScheduled
	f.drift.applyErrs["in"] = errors.New("db down")
	in := ApplyCarryOverInput{PostID: "o", Items: []CarryItem{{PostID: "a"}, {PostID: "s"}, {PostID: "in"}}}
	out, err := toolApplyCarryOver(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Saved, []CarriedOverPost{{PostID: "a", VersionNumber: 4}}) || !slices.Equal(out.Skipped, []CarrySkip{{PostID: "s", Reason: carrySkipScheduled}}) {
		t.Fatalf("out = %+v", out)
	}
	if !slices.Equal(out.Failed, []CarryFailure{{PostID: "in", Code: carryFailOther}}) {
		t.Errorf("failed = %+v", out.Failed)
	}
	if !slices.Equal(out.NotMade, []assistantkit.NotMade{{ID: "s", Reason: carrySkipScheduled}, {ID: "in", Reason: carryFailOther}}) {
		t.Errorf("not made = %+v", out.NotMade)
	}
	if out.Made != 1 || out.Total != 3 {
		t.Errorf("made %d of %d", out.Made, out.Total)
	}
	if s := stepOfOutput(t, out); s == nil || *s != (assistantkit.Step{Posts: 1}) {
		t.Errorf("step = %+v, want 1 post", s)
	}
	retry, notMade, made, ok := retryCarryOver(in, out)
	if !ok || len(retry.Items) != 1 || retry.Items[0].PostID != "in" || made != 1 || len(notMade) != 2 {
		t.Fatalf("retry %+v, not made %+v, made %d, ok %v", retry, notMade, made, ok)
	}
	if n := len(f.events[SSEEventCarryOverStarted]); n != 1 {
		t.Errorf("started %d times", n)
	}
}

// An adaptation edited while its change was written isn't offered: the
// change was written into its older text. A save over an edit is left
// alone too, and the save is given the text it was written from.
func TestCarryOver_NeverOverAnEdit(t *testing.T) {
	f := carryFixture()
	f.posts.behind["in"] = true
	f.drift.content["in"] = "Ships Thursday on Pinterest, new."
	f.drift.editsDuring["a"] = "Edited by hand while writing."
	plan, err := toolCarryOverEdits(f.ctx(t, "o"), CarryOverEditsInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Items) != 1 || plan.Items[0].PostID != "in" {
		t.Fatalf("items = %+v", plan.Items)
	}
	if !slices.ContainsFunc(plan.Skipped, func(s CarrySkip) bool { return s.PostID == "a" && s.Reason == carrySkipEdited }) {
		t.Errorf("skipped = %+v", plan.Skipped)
	}
	args := f.offers.rows[0].Args.(ApplyCarryOverInput)
	if len(args.Items) != 1 || args.Items[0].BaseDigest != piece.TextDigest("Ships Thursday on Pinterest.") {
		t.Fatalf("offer = %+v", args)
	}
	if _, err := toolApplyCarryOver(f.ctx(t, "o"), args); err != nil || !slices.Equal(f.drift.bases, []string{args.Items[0].BaseDigest}) {
		t.Fatalf("applied with %v, %v", f.drift.bases, err)
	}
	if got, ok := carrySkipOf(drift.ErrEditedSince); !ok || got != carrySkipEdited {
		t.Errorf("a save over an edit = %q", got)
	}
}

// A thread says how many posts it has and which change.
func TestThreadChange(t *testing.T) {
	cur := &models.Post{PlatformPostType: models.PostTypeThread, Content: "One\n\n***\n\nTwo",
		ThreadSegments: models.ThreadSegments{{Content: "One"}, {Content: "Two"}}}
	n, changed := threadChange(cur, "One\n\n***\n\nTwo, changed\n\n***\n\nThree", nil)
	if n != 3 || !slices.Equal(changed, []int{2, 3}) {
		t.Fatalf("posts %d, changed %v", n, changed)
	}
	if n, changed := threadChange(&models.Post{Content: "x"}, "y", nil); n != 0 || len(changed) != 0 {
		t.Fatalf("single post: %d, %v", n, changed)
	}
}
