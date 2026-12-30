package post_assistant

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
)

// adaptFixture is an original on LinkedIn adapted for X; the campaign runs
// on LinkedIn, X, Threads and Pinterest.
func adaptFixture() *setFixture {
	f := newSetFixture()
	f.post("o", "pLI", "li1", models.PostStatusDraft, "The launch.")
	f.post("a", "pX", "x1", models.PostStatusDraft, "The launch on X.")
	f.link("o", "a")
	f.accounts.active = append(f.accounts.active,
		models.SocialAccount{ID: "li2", Platform: "linkedin", DisplayName: "Acme Inc"},
		models.SocialAccount{ID: "pi1", Platform: "pinterest", DisplayName: "Acme Pins"},
		models.SocialAccount{ID: "tg1", Platform: "telegram", DisplayName: "Acme News"},
	)
	return f
}

// Asked for every other platform, it writes from the original for each
// connected account on the campaign's platforms that has no adaptation,
// offers them on one card, and creates nothing.
func TestAdaptPost_OffersEveryAccountWithoutAnAdaptation(t *testing.T) {
	f := adaptFixture()
	plan, err := toolAdaptPost(f.ctx(t, "a"), AdaptPostInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.adapt.calls) != 1 {
		t.Fatalf("adapt calls = %d", len(f.adapt.calls))
	}
	call := f.adapt.calls[0]
	if call.postID != "o" || !call.in.DryRun || call.in.Mode != adapt.ModeRewrite || call.in.Schedule != adapt.ScheduleSpread {
		t.Fatalf("adapt asked = %+v", call)
	}
	var got []string
	for _, tgt := range call.in.Targets {
		got = append(got, tgt.PlatformID+"/"+tgt.SocialAccountID)
	}
	// LinkedIn's first account is the original's and X's has the
	// adaptation; a second LinkedIn account counts on its own; Telegram is
	// not one of the campaign's platforms.
	if !slices.Equal(got, []string{"pLI/li2", "pTH/th1", "pPI/pi1"}) {
		t.Fatalf("targets = %v", got)
	}
	if !slices.Equal(plan.Skipped, []AdaptSkip{
		{PlatformID: "pLI", PlatformName: "LinkedIn", SocialAccountID: "li1", AccountName: "Marta Diaz", Code: adaptSkipInPiece},
		{PlatformID: "pX", PlatformName: "X", SocialAccountID: "x1", AccountName: "@acme", Code: adaptSkipInPiece},
	}) {
		t.Errorf("skipped = %+v", plan.Skipped)
	}
	if plan.SourcePostID != "o" || plan.SourceDigest != piece.TextDigest("The launch.") || len(plan.Targets) != 3 {
		t.Fatalf("plan = %+v", plan)
	}
	pin := plan.Targets[2]
	if pin.PostType != "image-post" || pin.Note != assistantkit.CardNoteNeedsImage || pin.Preview != "Copy for pPI" || pin.ScheduledAt == nil {
		t.Errorf("Pinterest target = %+v", pin)
	}
	offer := f.offers.rows[0]
	args := offer.Args.(CreateAdaptationsInput)
	if offer.Tool != "createAdaptations" || args.PostID != "a" || args.SourcePostID != "o" || len(args.Drafts) != 3 || args.Drafts[0].Content != "**Copy** for pLI" {
		t.Fatalf("offer = %+v", offer)
	}
	card := offer.Card
	if card.Action != assistantkit.CardActionAdapt || card.Count != 3 || card.Rows[0].Adaptation == nil || card.Rows[0].Adaptation.AccountName != "Acme Inc" {
		t.Fatalf("card = %+v", card)
	}
	if kept := card.Rows[3:]; len(kept) != 2 || kept[0].Skip.Code != adaptSkipInPiece {
		t.Errorf("kept rows = %+v", kept)
	}
	if n := len(f.events[SSEEventAdaptDraftWritten]); n != 3 {
		t.Errorf("adapt_draft_written %d times, want once per target", n)
	}
	if n := len(f.events[SSEEventAdaptPlanStarted]); n != 1 {
		t.Errorf("adapt_plan_started %d times", n)
	}
}

// Pinterest is left out before writing while the original has nothing to
// pin, and offered with no note once it has an image and a board.
func TestAdaptPost_PinterestNeedsAnImage(t *testing.T) {
	f := adaptFixture()
	f.noMedia()
	plan, err := toolAdaptPost(f.ctx(t, "a"), AdaptPostInput{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tgt := range f.adapt.calls[0].in.Targets {
		if tgt.PlatformID == "pPI" {
			t.Fatalf("Pinterest was written: %+v", f.adapt.calls[0].in.Targets)
		}
	}
	want := AdaptSkip{PlatformID: "pPI", PlatformName: "Pinterest", SocialAccountID: "pi1", AccountName: "Acme Pins", Code: adaptSkipNoImage}
	if i := slices.Index(plan.Skipped, want); i < 0 {
		t.Fatalf("skipped = %+v", plan.Skipped)
	}
	card := f.offers.rows[0].Card
	i := slices.IndexFunc(card.Rows, func(r assistantkit.CardRow) bool { return r.Skip != nil && r.Skip.Code == adaptSkipNoImage })
	if i < 0 || card.Rows[i].Value != "Pinterest Acme Pins" || card.Rows[i].Note != "has no image on the original yet" {
		t.Fatalf("card rows = %+v", card.Rows)
	}
	if plan.Step == nil || plan.Step.Drafts != 2 {
		t.Errorf("step = %+v, want 2 drafts", plan.Step)
	}

	f = adaptFixture()
	f.attach("o", "image/png")
	f.campaign.TargetPlatforms[3].Options = &models.CampaignPlatformOptions{DefaultBoards: map[string]string{"pi1": "b1"}}
	plan, err = toolAdaptPost(f.ctx(t, "a"), AdaptPostInput{})
	if err != nil {
		t.Fatal(err)
	}
	i = slices.IndexFunc(plan.Targets, func(tgt AdaptTarget) bool { return tgt.PlatformID == "pPI" })
	if i < 0 || plan.Targets[i].Note != "" {
		t.Fatalf("targets = %+v", plan.Targets)
	}
}

// Named targets: an account off the campaign's platforms is offered when
// named; one needing a reconnect and a platform switched off are skipped
// with why.
func TestAdaptPost_NamedTargets(t *testing.T) {
	f := adaptFixture()
	f.accounts.active = append(f.accounts.active, models.SocialAccount{ID: "fb1", Platform: "facebook", DisplayName: "Acme FB"})
	f.accounts.active[2].NeedsReconnect = new(true) // th1
	plan, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{Targets: []AdaptTargetInput{
		{Platform: "Telegram"}, {Platform: "Threads"}, {Platform: "Facebook"}, {Platform: "LinkedIn", Account: "Acme Inc"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, s := range plan.Skipped {
		codes = append(codes, s.PlatformID+":"+s.Code)
	}
	if !slices.Equal(codes, []string{"pTH:" + adaptSkipReconnect, "pFB:" + adaptSkipUnavailable}) {
		t.Errorf("skipped = %v", codes)
	}
	var targets []string
	for _, tgt := range plan.Targets {
		targets = append(targets, tgt.PlatformID+"/"+tgt.SocialAccountID)
	}
	if !slices.Equal(targets, []string{"pTG/tg1", "pLI/li2"}) {
		t.Errorf("targets = %v", targets)
	}

	// An account the user named that isn't connected is refused with the
	// ones that are.
	_, err = toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{Targets: []AdaptTargetInput{{Platform: "LinkedIn", Account: "Nobody"}}})
	if r, ok := errors.AsType[*assistantkit.Refusal](err); !ok || !slices.Contains(r.Alternatives, "Acme Inc") {
		t.Fatalf("err = %v", err)
	}
}

// A write that fails is listed, and the rest are offered; a card shows it.
func TestAdaptPost_OneWriteFails(t *testing.T) {
	f := adaptFixture()
	f.adapt.fail["th1"] = adapt.CodeWriterFailed
	plan, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Targets) != 2 || !slices.Equal(plan.Failed, []AdaptFailure{{PlatformID: "pTH", SocialAccountID: "th1", Code: adapt.CodeWriterFailed}}) {
		t.Fatalf("plan = %+v", plan)
	}
	rows := f.offers.rows[0].Card.Rows
	if last := rows[len(rows)-1]; last.Kind != assistantkit.CardRowKept || last.Skip.Code != adapt.CodeWriterFailed {
		t.Errorf("the failure isn't a kept row: %+v", rows)
	}
	// The offer carries its kept rows, for a card made afresh.
	args := f.offers.rows[0].Args.(CreateAdaptationsInput)
	if !slices.Equal(args.Skipped, plan.Skipped) || !slices.Equal(args.Failed, plan.Failed) {
		t.Errorf("args kept %+v, %+v", args.Skipped, args.Failed)
	}
}

// A spending limit is a refusal the client words, before the writing or
// during it; so is a request the service refuses.
func TestAdaptPost_Refusals(t *testing.T) {
	f := adaptFixture()
	f.adapt.err = &usage.LimitExceededError{}
	if _, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{}); !refusedWith(err, adapt.CodeUsageLimit) {
		t.Errorf("spending limit before = %v", err)
	}
	f.adapt.err = nil
	for _, id := range []string{"li2", "th1", "pi1"} {
		f.adapt.fail[id] = adapt.CodeUsageLimit
	}
	if _, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{}); !refusedWith(err, adapt.CodeUsageLimit) {
		t.Errorf("spending limit during = %v", err)
	}
	f.adapt.fail = map[string]string{}
	f.adapt.err = &adapt.Error{Code: adapt.CodeTooManyTargets, Msg: "at most 8 targets"}
	if _, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{}); !refusedWith(err, adapt.CodeTooManyTargets) {
		t.Errorf("a refused request = %v", err)
	}
	if len(f.offers.rows) != 0 {
		t.Errorf("offered %+v", f.offers.rows)
	}
}

func refusedWith(err error, code string) bool {
	r, ok := errors.AsType[*assistantkit.Refusal](err)
	return ok && r.Code == code
}

// More than eight accounts: it asks which.
func TestAdaptPost_TooMany(t *testing.T) {
	f := adaptFixture()
	for i := range 8 {
		f.accounts.active = append(f.accounts.active, models.SocialAccount{ID: "x" + string(rune('a'+i)), Platform: "twitter", Username: "acme" + string(rune('a'+i))})
	}
	_, err := toolAdaptPost(f.ctx(t, "o"), AdaptPostInput{})
	if r, ok := errors.AsType[*assistantkit.Refusal](err); !ok || len(r.Alternatives) != 11 {
		t.Fatalf("err = %v", err)
	}
	if len(f.adapt.calls) != 0 {
		t.Errorf("wrote %d", len(f.adapt.calls))
	}
}

// The notes on an offered draft.
func TestAdaptNote(t *testing.T) {
	plats := map[string]*models.Platform{}
	for i := range setPlatforms {
		plats[setPlatforms[i].ZernioID] = &setPlatforms[i]
	}
	pin := adaptCandidate{platform: plats["pinterest"], account: &models.SocialAccount{ID: "pi1"}}
	tg := adaptCandidate{platform: plats["telegram"], account: &models.SocialAccount{ID: "tg1"}}
	campaign := &models.Campaign{}
	withBoard := &models.Campaign{TargetPlatforms: models.CampaignPlatforms{{ID: "pPI", Options: &models.CampaignPlatformOptions{DefaultBoards: map[string]string{"pi1": "b1"}}}}}
	images := map[string]int{platforms.KindImage: 1}
	for _, tc := range []struct {
		c        adaptCandidate
		postType string
		media    map[string]int
		campaign *models.Campaign
		want     string
	}{
		{pin, "image-post", nil, withBoard, assistantkit.CardNoteNeedsImage},
		{pin, "video", images, withBoard, assistantkit.CardNoteNeedsVideo},
		{pin, "image-post", images, campaign, assistantkit.CardNoteBoardRequired},
		{pin, "image-post", images, withBoard, ""},
		{tg, "text-post", images, campaign, assistantkit.CardNoteCaptionLimit},
		{tg, "text-post", nil, campaign, ""},
	} {
		if got := adaptNote(tc.c, tc.postType, tc.media, tc.campaign); got != tc.want {
			t.Errorf("%s %s %v: %q, want %q", tc.c.platform.Name, tc.postType, tc.media, got, tc.want)
		}
	}
}

// A confirm creates exactly the offered drafts, at their dates, with no
// writing, and says each one as it is made.
func TestCreateAdaptations(t *testing.T) {
	f := adaptFixture()
	f.adapt.fail["th1"] = adapt.CodeTimeout
	f.adapt.fail["pi1"] = adapt.CodeAccountInPiece
	in := CreateAdaptationsInput{PostID: "o", SourcePostID: "o", SourceDigest: piece.TextDigest("The launch."), Drafts: []AdaptDraft{
		{PlatformID: "pLI", SocialAccountID: "li2", PostType: "text-post", ScheduledAt: "2026-12-30T09:00:00Z", Content: "For LinkedIn."},
		{PlatformID: "pTH", SocialAccountID: "th1", PostType: "text-post", Content: "For Threads."},
		{PlatformID: "pPI", SocialAccountID: "pi1", PostType: "image-post", Content: "For Pinterest."},
	}}
	out, err := toolCreateAdaptations(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	call := f.adapt.calls[0].in
	if call.Original != "o" || call.OriginalDigest != in.SourceDigest {
		t.Errorf("the create isn't bound to its original: %q, %q", call.Original, call.OriginalDigest)
	}
	if call.DryRun || len(call.Targets) != 0 || len(call.Drafts) != 3 || call.Drafts[0].Content != "For LinkedIn." ||
		!call.Drafts[0].ScheduledAt.Equal(time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)) || call.Drafts[1].ScheduledAt != nil {
		t.Fatalf("adapt asked = %+v", call)
	}
	if len(out.Posts) != 1 || out.Posts[0].ScheduledAt == nil || *out.Posts[0].ScheduledAt != "2026-12-30T09:00:00Z" || out.Made != 1 || out.Total != 3 {
		t.Fatalf("out = %+v", out)
	}
	if n := len(f.events[SSEEventAdaptDraftCreated]); n != 1 {
		t.Errorf("adapt_draft_created %d times, want once per draft made", n)
	}
	if out.Step == nil || out.Step.Drafts != 1 {
		t.Errorf("step = %+v, want 1 draft", out.Step)
	}
	// Only the timeout is worth trying again.
	retry, _, made, ok := retryAdaptations(in, out)
	if !ok || len(retry.Drafts) != 1 || retry.Drafts[0].SocialAccountID != "th1" || made != 1 {
		t.Fatalf("retry %+v, made %d, ok %v", retry, made, ok)
	}
}

// A confirm after the original's text changed creates nothing; a draft
// whose account joined the set or was disconnected meanwhile is dropped.
func TestAdaptStillHolds(t *testing.T) {
	f := adaptFixture()
	in := CreateAdaptationsInput{PostID: "o", SourcePostID: "o", SourceDigest: piece.TextDigest("The launch."), Drafts: []AdaptDraft{
		{PlatformID: "pLI", SocialAccountID: "li2", Content: "a"},
		{PlatformID: "pX", SocialAccountID: "x1", Content: "b"},
		{PlatformID: "pTG", SocialAccountID: "gone", Content: "c"},
	}}
	fresh, changes, err := adaptStillHolds(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Drafts) != 1 || fresh.Drafts[0].SocialAccountID != "li2" || len(changes) != 2 {
		t.Fatalf("fresh %+v, changes %+v", fresh, changes)
	}
	f.posts.posts["o"].Content = "A new launch."
	if _, _, err := adaptStillHolds(f.ctx(t, "o"), in); err == nil {
		t.Fatal("an offer written from an older original holds")
	}

	// Another post made the original: the drafts were written from this one.
	f.posts.posts["o"].Content = "The launch."
	f.posts.posts["o"].Piece = nil
	f.posts.posts["a"].Piece = &models.PieceSummary{IsOriginal: true}
	if _, _, err := adaptStillHolds(f.ctx(t, "o"), in); err == nil {
		t.Fatal("an offer on an original that is no longer one holds")
	}
}

// A card made afresh repeats the offer's kept rows still true: an account
// that joined the set is a skip of its own, as is a failed one that did; a
// platform still off and an account still to reconnect stay; an account
// reconnected or disconnected since is dropped.
func TestAdaptStillHolds_KeptRows(t *testing.T) {
	f := adaptFixture()
	f.post("b", "pTG", "tg1", models.PostStatusDraft, "The launch on Telegram.")
	f.link("o", "a", "b")
	f.accounts.active = append(f.accounts.active, models.SocialAccount{ID: "x2", Platform: "twitter", Username: "acme2", NeedsReconnect: new(true)})
	in := CreateAdaptationsInput{PostID: "o", SourcePostID: "o", SourceDigest: piece.TextDigest("The launch."),
		Drafts: []AdaptDraft{
			{PlatformID: "pLI", SocialAccountID: "li2", Content: "a"},
			{PlatformID: "pX", SocialAccountID: "x1", Content: "b"},
		},
		Skipped: []AdaptSkip{
			{PlatformID: "pLI", PlatformName: "LinkedIn", SocialAccountID: "li1", AccountName: "Marta Diaz", Code: adaptSkipInPiece},
			{PlatformID: "pFB", PlatformName: "Facebook", Code: adaptSkipUnavailable},
			{PlatformID: "pTH", PlatformName: "Threads", SocialAccountID: "th1", AccountName: "@acme.th", Code: adaptSkipReconnect},
			{PlatformID: "pX", PlatformName: "X", SocialAccountID: "x2", AccountName: "@acme2", Code: adaptSkipReconnect},
			{PlatformID: "pX", PlatformName: "X", SocialAccountID: "x9", Code: adaptSkipReconnect},
		},
		Failed: []AdaptFailure{
			{PlatformID: "pPI", SocialAccountID: "pi1", Code: adapt.CodeWriterFailed},
			{PlatformID: "pTG", SocialAccountID: "tg1", Code: adapt.CodeTimeout},
			{PlatformID: "pTG", SocialAccountID: "tg9", Code: adapt.CodeWriterFailed},
		},
	}
	ctx := f.ctx(t, "o")
	fresh, _, err := adaptStillHolds(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.Drafts) != 1 || fresh.Drafts[0].SocialAccountID != "li2" {
		t.Fatalf("drafts = %+v", fresh.Drafts)
	}
	if !slices.Equal(fresh.Skipped, []AdaptSkip{
		{PlatformID: "pLI", PlatformName: "LinkedIn", SocialAccountID: "li1", AccountName: "Marta Diaz", Code: adaptSkipInPiece},
		{PlatformID: "pFB", PlatformName: "Facebook", Code: adaptSkipUnavailable},
		{PlatformID: "pX", PlatformName: "X", SocialAccountID: "x2", AccountName: "@acme2", Code: adaptSkipReconnect},
		{PlatformID: "pTG", PlatformName: "Telegram", SocialAccountID: "tg1", AccountName: "Acme News", Code: adaptSkipInPiece},
		{PlatformID: "pX", PlatformName: "X", SocialAccountID: "x1", AccountName: "@acme", Code: adaptSkipInPiece},
	}) {
		t.Errorf("skipped = %+v", fresh.Skipped)
	}
	if !slices.Equal(fresh.Failed, []AdaptFailure{{PlatformID: "pPI", SocialAccountID: "pi1", Code: adapt.CodeWriterFailed}}) {
		t.Errorf("failed = %+v", fresh.Failed)
	}
	card := adaptGate.Card(ctx, fresh)
	var kept []string
	for _, r := range card.Rows[1:] {
		kept = append(kept, r.Skip.SocialAccountID+":"+r.Skip.Code)
	}
	if !slices.Equal(kept, []string{"li1:" + adaptSkipInPiece, ":" + adaptSkipUnavailable, "x2:" + adaptSkipReconnect,
		"tg1:" + adaptSkipInPiece, "x1:" + adaptSkipInPiece, "pi1:" + adapt.CodeWriterFailed}) {
		t.Errorf("fresh card's kept rows = %v", kept)
	}

	// An account that got an adaptation and was then disconnected is gone,
	// not a skip with no name.
	f.accounts.active = slices.DeleteFunc(f.accounts.active, func(a models.SocialAccount) bool { return a.ID == "x1" })
	fresh, changes, err := adaptStillHolds(ctx, in)
	if err != nil || slices.ContainsFunc(fresh.Skipped, func(s AdaptSkip) bool { return s.SocialAccountID == "x1" }) {
		t.Fatalf("skipped %+v, err %v", fresh.Skipped, err)
	}
	if !slices.ContainsFunc(changes, func(c assistantkit.Change) bool { return c.Reason == "the X account was disconnected" }) {
		t.Errorf("changes = %+v", changes)
	}

	// Nothing changed: the offer stands as it was, kept rows and all.
	same, changes, err := adaptStillHolds(ctx, CreateAdaptationsInput{PostID: "o", SourcePostID: "o", SourceDigest: in.SourceDigest,
		Drafts: in.Drafts[:1], Skipped: in.Skipped, Failed: in.Failed})
	if err != nil || len(changes) != 0 || !slices.Equal(same.Skipped, in.Skipped) || !slices.Equal(same.Failed, in.Failed) {
		t.Fatalf("same %+v, changes %+v, err %v", same, changes, err)
	}
}

// Pinterest's skip for want of an image stays on a card made afresh while
// the original still has none, and drops once it has one.
func TestAdaptStillHolds_NoImageSkip(t *testing.T) {
	f := adaptFixture()
	f.noMedia()
	pin := AdaptSkip{PlatformID: "pPI", PlatformName: "Pinterest", SocialAccountID: "pi1", AccountName: "Acme Pins", Code: adaptSkipNoImage}
	// X's account has an adaptation already, so the offer is made afresh.
	in := CreateAdaptationsInput{PostID: "o", SourcePostID: "o", SourceDigest: piece.TextDigest("The launch."),
		Drafts:  []AdaptDraft{{PlatformID: "pLI", SocialAccountID: "li2", Content: "a"}, {PlatformID: "pX", SocialAccountID: "x1", Content: "b"}},
		Skipped: []AdaptSkip{pin}}
	fresh, _, err := adaptStillHolds(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(fresh.Skipped, pin) {
		t.Fatalf("skipped = %+v, want Pinterest still waiting on an image", fresh.Skipped)
	}

	f.attach("o", "image/jpeg")
	fresh, _, err = adaptStillHolds(f.ctx(t, "o"), in)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(fresh.Skipped, func(s AdaptSkip) bool { return s.Code == adaptSkipNoImage }) {
		t.Fatalf("skipped = %+v, want Pinterest's skip gone once the original has an image", fresh.Skipped)
	}
}

// A retry offers only the drafts it tries again, without the first offer's
// kept rows.
func TestRetryAdaptations_DropsKeptRows(t *testing.T) {
	in := CreateAdaptationsInput{SourcePostID: "o", Drafts: []AdaptDraft{{PlatformID: "pTH", SocialAccountID: "th1"}},
		Skipped: []AdaptSkip{{PlatformID: "pFB", Code: adaptSkipUnavailable}}, Failed: []AdaptFailure{{PlatformID: "pPI", SocialAccountID: "pi1", Code: adapt.CodeWriterFailed}}}
	out := &AdaptationsPayload{Failed: []AdaptFailure{{PlatformID: "pTH", SocialAccountID: "th1", Code: adapt.CodeTimeout}}}
	retry, _, _, ok := retryAdaptations(in, out)
	if !ok || len(retry.Drafts) != 1 || retry.Skipped != nil || retry.Failed != nil {
		t.Fatalf("retry = %+v", retry)
	}
}

// A card made afresh keeps each draft's parts and note.
func TestPlanOfDrafts_KeepsPartsAndNotes(t *testing.T) {
	f := adaptFixture()
	plan := f.ctxState(t, "o").planOfDrafts(t.Context(), CreateAdaptationsInput{Drafts: []AdaptDraft{
		{PlatformID: "pX", SocialAccountID: "x1", PostType: "thread", Content: "One\n\n***\n\nTwo", Parts: 2},
		{PlatformID: "pPI", SocialAccountID: "pi1", PostType: "image-post", Content: "Pin", Note: assistantkit.CardNoteNeedsImage},
	}})
	if plan.Targets[0].Parts != 2 || plan.Targets[1].Note != assistantkit.CardNoteNeedsImage || plan.Targets[0].AccountName != "@acme" {
		t.Fatalf("targets = %+v", plan.Targets)
	}
}
