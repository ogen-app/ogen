package post_assistant

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/sync/errgroup"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/drift"
	"github.com/ogen-app/ogen/src/usecase/post_actions/update"
)

// carryParallel is how many adaptations carryOverEdits writes at once.
const carryParallel = 3

// Why an adaptation is left out of a carry-over.
const (
	carrySkipPublished = "published"
	carrySkipScheduled = "scheduled"
	carrySkipInStep    = "not_behind"
	carrySkipRemoved   = "removed"
	carrySkipEdited    = "edited"
)

// Why an adaptation's change wasn't written.
const (
	carryFailWriter = "writer_failed"
	carryFailUsage  = "usage_limit_exceeded"
	carryFailOther  = "internal"
)

// CarryOverEditsInput is the input for the carryOverEdits tool.
type CarryOverEditsInput struct {
	PostIDs []string `json:"postIds,omitempty" jsonschema:"description=The adaptations to bring in step, by id from the On N platforms section. Omit for every adaptation behind the original. In an adaptation's own thread, when the user doesn't say everywhere or all of them, pass just that post."`
}

// ApplyCarryOverInput is what a confirmed carry-over offer saves.
type ApplyCarryOverInput struct {
	// PostID binds the offer to the post it was made on.
	PostID string      `json:"postId,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
	Items  []CarryItem `json:"items"`
	// Skipped and Failed are the offer's kept rows, so a card made afresh
	// repeats the ones still true. Saving ignores them.
	Skipped []CarrySkip    `json:"skipped,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
	Failed  []CarryFailure `json:"failed,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
}

// CarryItem is one adaptation's new text, in step with the original's
// version ToVersionID; BaseDigest is the digest of the adaptation's text it
// was written from.
type CarryItem struct {
	PostID        string `json:"postId"`
	Content       string `json:"content"`
	FromVersionID string `json:"fromVersionId"`
	ToVersionID   string `json:"toVersionId"`
	BaseDigest    string `json:"baseDigest"`
}

// toolCarryOverEdits writes the original's change into each adaptation behind
// it, in its own wording, and offers the changes to save. Nothing is saved.
func toolCarryOverEdits(ctx context.Context, in CarryOverEditsInput) (*CarryOverPlanPayload, error) {
	st := getRequestState(ctx)
	if st.drift == nil {
		return nil, assistantkit.Refused("carrying a change over isn't available")
	}
	post, err := st.repos.Posts.GetByID(ctx, st.postID)
	if err != nil {
		return nil, writeErr(err, "load post")
	}
	pc := post.Piece
	if pc == nil {
		return nil, assistantkit.Refused("this post has no adaptations to carry a change over to")
	}
	targets, skipped := carryTargets(pc, in.PostIDs)
	plan := &CarryOverPlanPayload{OriginalPostID: pc.OriginalPostID, Items: []CarryPlanItem{}, Skipped: skipped, Failed: []CarryFailure{}}
	if len(targets) == 0 {
		return nil, assistantkit.RefusedCode("nothing_behind", "no adaptation needs the original's change"+skipNote(skipped))
	}
	emit(st.onEvent, SSEEventCarryOverPlanStarted, CarryOverPlanStartedEventPayload{Total: len(targets), Skipped: len(skipped)})

	proposals := make([]*drift.Proposal, len(targets))
	errs := make([]error, len(targets))
	var g errgroup.Group
	g.SetLimit(carryParallel)
	for i, m := range targets {
		g.Go(func() error {
			proposals[i], errs[i] = st.drift.CarryOver(ctx, m.PostID, st.actor)
			return nil
		})
	}
	_ = g.Wait()

	args := ApplyCarryOverInput{PostID: st.postID}
	for i, m := range targets {
		if reason, ok := carrySkipOf(errs[i]); ok {
			plan.Skipped = append(plan.Skipped, CarrySkip{PostID: m.PostID, PlatformID: m.PlatformID, SocialAccountID: m.SocialAccountID, Reason: reason})
			continue
		}
		if errs[i] != nil {
			plan.Failed = append(plan.Failed, CarryFailure{PostID: m.PostID, Code: carryFailureOf(errs[i])})
			continue
		}
		args.Items = append(args.Items, CarryItem{PostID: m.PostID, Content: proposals[i].Content,
			FromVersionID: proposals[i].FromVersionID, ToVersionID: proposals[i].ToVersionID, BaseDigest: piece.TextDigest(proposals[i].Base)})
	}
	if len(args.Items) == 0 && len(plan.Failed) > 0 && !slices.ContainsFunc(plan.Failed, func(f CarryFailure) bool { return f.Code != carryFailUsage }) {
		return nil, assistantkit.RefusedCode(carryFailUsage, "the workspace has reached its AI spending limit, so the change couldn't be written")
	}
	views, err := st.carryViews(ctx, args.Items)
	if err != nil {
		return nil, err
	}
	// An adaptation edited while its change was written isn't offered: the
	// change was written into its older text.
	written, inStep := args.Items[:0:0], views[:0:0]
	for i, it := range args.Items {
		if v := views[i]; piece.TextDigest(v.current.Content) != it.BaseDigest {
			plan.Skipped = append(plan.Skipped, CarrySkip{PostID: it.PostID, PlatformID: v.current.PlatformID, SocialAccountID: v.current.SocialAccountID, Reason: carrySkipEdited})
			continue
		}
		written, inStep = append(written, it), append(inStep, views[i])
		plan.Items = append(plan.Items, views[i].item)
	}
	args.Items, views = written, inStep
	if len(args.Items) > 0 {
		plan.ToVersionID = args.Items[0].ToVersionID
		args.Skipped, args.Failed = plan.Skipped, plan.Failed
		card := carryCard(views, carryKept(args))
		plan.ProposalID, err = assistantkit.Offer(ctx, assistantkit.Proposal{Tool: "applyCarryOver", Args: args, Summary: carrySummary(len(args.Items)), Card: card})
		if err != nil {
			return nil, fmt.Errorf("offer the changes: %w", err)
		}
	}
	plan.Step = postsStep(len(plan.Items))
	st.carryOverPlan = plan
	return plan, nil
}

// carryTargets are the members of pc to write the original's change into:
// those named in ids, or every adaptation behind the original. Published and
// scheduled ones, and named ones that are in step or gone, are left out with
// why.
func carryTargets(pc *models.PieceSummary, ids []string) ([]models.PieceMember, []CarrySkip) {
	named := len(ids) > 0
	if !named {
		for _, m := range pc.Members {
			if m.PostID != pc.OriginalPostID {
				ids = append(ids, m.PostID)
			}
		}
	}
	var targets []models.PieceMember
	skipped := []CarrySkip{}
	for _, id := range ids {
		i := slices.IndexFunc(pc.Members, func(m models.PieceMember) bool { return m.PostID == id })
		if i < 0 || id == pc.OriginalPostID {
			if named {
				skipped = append(skipped, CarrySkip{PostID: id, Reason: cmpIf(i < 0, carrySkipRemoved, carrySkipInStep)})
			}
			continue
		}
		m := pc.Members[i]
		skip := CarrySkip{PostID: m.PostID, PlatformID: m.PlatformID, SocialAccountID: m.SocialAccountID}
		switch {
		case m.Status == models.PostStatusPublished:
			skip.Reason = carrySkipPublished
		case !m.BehindOriginal:
			if named {
				skip.Reason = carrySkipInStep
			}
		case m.Status == models.PostStatusScheduled:
			skip.Reason = carrySkipScheduled
		default:
			targets = append(targets, m)
			continue
		}
		if skip.Reason != "" {
			skipped = append(skipped, skip)
		}
	}
	return targets, skipped
}

// cmpIf is a when cond holds, else b.
func cmpIf(cond bool, a, b string) string {
	if cond {
		return a
	}
	return b
}

// carrySkipOf is why a carry-over or its save left an adaptation alone, when
// err says it did.
func carrySkipOf(err error) (string, bool) {
	switch {
	case errors.Is(err, drift.ErrNotBehind):
		return carrySkipInStep, true
	case errors.Is(err, drift.ErrPublished):
		return carrySkipPublished, true
	case errors.Is(err, drift.ErrScheduled):
		return carrySkipScheduled, true
	case errors.Is(err, drift.ErrEditedSince):
		return carrySkipEdited, true
	case errors.Is(err, drift.ErrNotInPiece), errors.Is(err, drift.ErrPostNotFound), errors.Is(err, drift.ErrIsOriginal),
		errors.Is(err, drift.ErrVersionNotOfOriginal):
		return carrySkipRemoved, true
	}
	return "", false
}

// carryFailureOf is the code of a carry-over that failed.
func carryFailureOf(err error) string {
	if _, ok := errors.AsType[*usage.LimitExceededError](err); ok {
		return carryFailUsage
	}
	if errors.Is(err, drift.ErrWriterFailed) || errors.Is(err, drift.ErrCarrierUnavailable) {
		return carryFailWriter
	}
	return carryFailOther
}

// skipNote lists why adaptations were left out, for a refusal.
func skipNote(skipped []CarrySkip) string {
	if len(skipped) == 0 {
		return ""
	}
	reasons := make([]string, len(skipped))
	for i, s := range skipped {
		reasons[i] = s.PostID + " " + carrySkipWords(s.Reason)
	}
	return " (" + strings.Join(reasons, "; ") + ")"
}

// carrySkipWords is why an adaptation is left alone, in words.
func carrySkipWords(reason string) string {
	switch reason {
	case carrySkipPublished:
		return "is published, so it stays as it is"
	case carrySkipScheduled:
		return "is scheduled, so its text is locked; unschedule it first"
	case carrySkipInStep:
		return "is already in step with the original"
	case carrySkipEdited:
		return "was edited while the change was written; ask again to write it into the new text"
	}
	return "is no longer an adaptation of this original"
}

// carryView is an adaptation as it is and with the change, for the offer.
type carryView struct {
	current *models.Post
	item    CarryPlanItem
	carry   assistantkit.CardCarry
}

// carryViews reads the adaptations of items and lays each one's change out:
// its thread length, the thread posts it changes and the lines.
func (st *requestState) carryViews(ctx context.Context, items []CarryItem) ([]carryView, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.PostID
	}
	posts, err := st.repos.Posts.Query(ctx, models.PostQuery{IDs: ids})
	if err != nil {
		return nil, fmt.Errorf("read the adaptations: %w", err)
	}
	var members []models.PieceMember
	for _, p := range posts {
		members = append(members, models.PieceMember{SocialAccountID: p.SocialAccountID})
	}
	accounts := accountNames(ctx, st.repos, members)
	out := make([]carryView, 0, len(items))
	for _, it := range items {
		i := slices.IndexFunc(posts, func(p models.Post) bool { return p.ID == it.PostID })
		if i < 0 {
			return nil, assistantkit.Refused("an adaptation was deleted while I worked on it; ask again")
		}
		cur := &posts[i]
		threadPosts, changed := threadChange(cur, it.Content, st.platformByID(cur.PlatformID))
		lines := textdiff.Targeted(cur.Content, it.Content)
		if lines == nil {
			lines = textdiff.Lines(cur.Content, it.Content)
		}
		carry := assistantkit.CardCarry{PostID: cur.ID, PlatformID: cur.PlatformID, SocialAccountID: cur.SocialAccountID,
			AccountName: accounts[cur.SocialAccountID], ThreadPosts: threadPosts, ChangedPosts: changed, Lines: lines}
		out = append(out, carryView{current: cur, carry: carry, item: CarryPlanItem{
			PostID: cur.ID, PlatformID: cur.PlatformID, SocialAccountID: cur.SocialAccountID, AccountName: carry.AccountName,
			Status: string(cur.Status), ThreadPosts: threadPosts, ChangedPosts: changed, Lines: lines, Chars: utf8.RuneCountInString(it.Content),
		}})
	}
	return out, nil
}

// threadChange is, for a thread, how many posts it has with content and the
// 1-based posts whose text differs from cur's; 0 and none for a single post.
func threadChange(cur *models.Post, content string, p *models.Platform) (int, []int) {
	changed := []int{}
	if !cur.IsThread() {
		return 0, changed
	}
	next := *cur
	next.Content = content
	update.ApplyThreadSegments(&next, update.ThreadLimitOf(p))
	for i, seg := range next.ThreadSegments {
		if i >= len(cur.ThreadSegments) || cur.ThreadSegments[i].Content != seg.Content {
			changed = append(changed, i+1)
		}
	}
	return len(next.ThreadSegments), changed
}

// carrySummary describes a carry-over offer.
func carrySummary(n int) string {
	return "Carry the original's change over to " + countOf(n, "post", "posts")
}

// carryCard is a carry-over offer's card: a carry row per adaptation it
// changes, then kept.
func carryCard(views []carryView, kept []assistantkit.CardRow) *assistantkit.Card {
	c := &assistantkit.Card{Verb: "Apply to " + countOf(len(views), "post", "posts"), Action: assistantkit.CardActionCarryOver, Count: len(views)}
	for _, v := range views {
		carry := v.carry
		value := fmt.Sprintf("%s: %s", cmpIf(carry.AccountName != "", carry.AccountName, carry.PostID), countOf(changedLines(carry.Lines), "line changes", "lines change"))
		c.Rows = append(c.Rows, assistantkit.CardRow{Kind: assistantkit.CardRowCarry, Label: carry.PostID, Value: value, Carry: &carry})
	}
	c.Rows = append(c.Rows, kept...)
	return c
}

// changedLines counts the lines a diff's runs change: the longer side of
// each.
func changedLines(runs []textdiff.Change) int {
	n := 0
	for _, r := range runs {
		n += max(len(r.Before), len(r.After))
	}
	return n
}

// skipRows are kept rows for adaptations left out.
func skipRows(skipped []CarrySkip) []assistantkit.CardRow {
	rows := make([]assistantkit.CardRow, len(skipped))
	for i, s := range skipped {
		rows[i] = assistantkit.CardRow{Kind: assistantkit.CardRowKept, Label: s.PostID, Value: "Left as it is", Note: carrySkipWords(s.Reason),
			Skip: &assistantkit.CardSkip{Code: s.Reason, PlatformID: s.PlatformID, SocialAccountID: s.SocialAccountID, PostID: s.PostID}}
	}
	return rows
}

// failRows are kept rows for adaptations whose change wasn't written.
func failRows(failed []CarryFailure) []assistantkit.CardRow {
	rows := make([]assistantkit.CardRow, len(failed))
	for i, f := range failed {
		rows[i] = assistantkit.CardRow{Kind: assistantkit.CardRowKept, Label: f.PostID, Value: "Not written", Note: "the change couldn't be written (" + f.Code + ")",
			Skip: &assistantkit.CardSkip{Code: f.Code, PostID: f.PostID}}
	}
	return rows
}

// carryKept are the kept rows of in's offer: the adaptations left out, then
// those whose change wasn't written.
func carryKept(in ApplyCarryOverInput) []assistantkit.CardRow {
	return append(skipRows(in.Skipped), failRows(in.Failed)...)
}

// carryGate checks a confirmed carry-over again: an adaptation edited,
// scheduled, published or moved out since, or one whose original changed
// again, is dropped, and the rest are offered afresh with the kept rows
// still true.
var carryGate = assistantkit.Gate[ApplyCarryOverInput]{
	Recheck: carryStillHolds,
	Summary: func(in ApplyCarryOverInput) string { return carrySummary(len(in.Items)) },
	Card: func(ctx context.Context, in ApplyCarryOverInput) *assistantkit.Card {
		st, ok := requestStateFrom(ctx)
		if !ok {
			return nil
		}
		views, err := st.carryViews(ctx, in.Items)
		if err != nil {
			return nil
		}
		return carryCard(views, carryKept(in))
	},
}

// carryStillHolds is in without the items whose adaptation or original
// changed since the offer, with what changed. An item dropped is a skip of
// its own, and of the offer's skips and failures only those still true
// stay.
func carryStillHolds(ctx context.Context, in ApplyCarryOverInput) (ApplyCarryOverInput, []assistantkit.Change, error) {
	st := getRequestState(ctx)
	post, err := st.repos.Posts.GetByID(ctx, st.postID)
	if err != nil {
		return in, nil, writeErr(err, "load post")
	}
	if post.Piece == nil {
		return in, nil, assistantkit.Refused("this post no longer has adaptations")
	}
	originalID := post.Piece.OriginalPostID
	original := post
	if originalID != post.ID {
		if original, err = st.repos.Posts.GetByID(ctx, originalID); err != nil {
			return in, nil, writeErr(err, "load the original")
		}
	}
	versions, err := st.repos.Versions.ListByPostID(ctx, originalID)
	if err != nil {
		return in, nil, fmt.Errorf("read the original's versions: %w", err)
	}
	ids := make([]string, len(in.Items))
	for i, it := range in.Items {
		ids[i] = it.PostID
	}
	posts, err := st.repos.Posts.Query(ctx, models.PostQuery{IDs: ids})
	if err != nil {
		return in, nil, fmt.Errorf("read the adaptations: %w", err)
	}
	fresh := in
	fresh.Items = nil
	var changes []assistantkit.Change
	var dropped []CarrySkip
	for _, it := range in.Items {
		i := slices.IndexFunc(posts, func(p models.Post) bool { return p.ID == it.PostID })
		if change, skip, ok := carryChange(posts, i, post.Piece.ID, original, versions, it); ok {
			changes = append(changes, change)
			if skip.Reason != "" {
				dropped = append(dropped, skip)
			}
			continue
		}
		fresh.Items = append(fresh.Items, it)
	}
	if len(fresh.Items) == 0 {
		return in, changes, assistantkit.Refused("every adaptation changed since the offer; ask again")
	}
	if len(changes) > 0 {
		fresh.Skipped, fresh.Failed = carryKeptNow(post.Piece, in.Skipped, in.Failed)
		fresh.Skipped = append(fresh.Skipped, dropped...)
	}
	return fresh, changes, nil
}

// carryChange is what changed for item it since the offer: its adaptation,
// posts[i] (i < 0 when gone), or the original, whose versions are given.
// skip is the adaptation left out for it, with no reason when the original
// changed.
func carryChange(posts []models.Post, i int, pieceID string, original *models.Post, versions []models.PostVersion, it CarryItem) (change assistantkit.Change, skip CarrySkip, ok bool) {
	skip = CarrySkip{PostID: it.PostID}
	if i < 0 || posts[i].PieceID == nil || *posts[i].PieceID != pieceID {
		skip.Reason = carrySkipRemoved
		return assistantkit.Change{Reason: it.PostID + " is no longer an adaptation of this original", Code: assistantkit.ChangeDeleted, Item: "post", Count: 1}, skip, true
	}
	p := posts[i]
	skip.PlatformID, skip.SocialAccountID = p.PlatformID, p.SocialAccountID
	switch {
	case p.Status == models.PostStatusPublished:
		skip.Reason = carrySkipPublished
		return assistantkit.Change{Reason: it.PostID + " was published", Code: assistantkit.ChangePublished, Item: "post", Count: 1}, skip, true
	case p.Status == models.PostStatusScheduled:
		skip.Reason = carrySkipScheduled
		return assistantkit.Change{Reason: it.PostID + " was scheduled, so its text is locked", Code: assistantkit.ChangeScheduled, Item: "post", Count: 1}, skip, true
	case piece.TextDigest(p.Content) != it.BaseDigest:
		skip.Reason = carrySkipEdited
		return assistantkit.Change{Reason: it.PostID + " was edited since the change was written", Code: assistantkit.ChangeOther, Item: "post", Count: 1}, skip, true
	}
	v := slices.IndexFunc(versions, func(v models.PostVersion) bool { return v.ID == it.ToVersionID })
	if v < 0 || versions[v].Content != original.Content {
		return assistantkit.Change{Reason: "the original changed again since the change was written", Code: assistantkit.ChangeOther, Item: "post", Count: 1}, CarrySkip{}, true
	}
	return assistantkit.Change{}, CarrySkip{}, false
}

// carryKeptNow is an offer's skips and failures as pc now has them: one gone
// from the set, published, in step or scheduled is a skip for that; an edit
// skip or a failure otherwise stays as it was, and any other skip no longer
// holds and is dropped.
func carryKeptNow(pc *models.PieceSummary, skipped []CarrySkip, failed []CarryFailure) ([]CarrySkip, []CarryFailure) {
	var keptSkips []CarrySkip
	var keptFails []CarryFailure
	for _, s := range skipped {
		if now, ok := carrySkipNow(pc, s); ok {
			keptSkips = append(keptSkips, now)
		} else if s.Reason == carrySkipEdited {
			keptSkips = append(keptSkips, s)
		}
	}
	for _, f := range failed {
		if now, ok := carrySkipNow(pc, CarrySkip{PostID: f.PostID}); ok {
			keptSkips = append(keptSkips, now)
		} else {
			keptFails = append(keptFails, f)
		}
	}
	return keptSkips, keptFails
}

// carrySkipNow is s with why pc leaves its adaptation out of a carry-over
// now, as carryTargets would; ok is false when nothing does.
func carrySkipNow(pc *models.PieceSummary, s CarrySkip) (CarrySkip, bool) {
	if s.PostID == pc.OriginalPostID {
		s.Reason = carrySkipInStep
		return s, true
	}
	i := slices.IndexFunc(pc.Members, func(m models.PieceMember) bool { return m.PostID == s.PostID })
	if i < 0 {
		s.Reason = carrySkipRemoved
		return s, true
	}
	m := pc.Members[i]
	s.PlatformID, s.SocialAccountID = m.PlatformID, m.SocialAccountID
	switch {
	case m.Status == models.PostStatusPublished:
		s.Reason = carrySkipPublished
	case !m.BehindOriginal:
		s.Reason = carrySkipInStep
	case m.Status == models.PostStatusScheduled:
		s.Reason = carrySkipScheduled
	default:
		return s, false
	}
	return s, true
}

// toolApplyCarryOver saves each offered change as a new version of its
// adaptation, in step with the original. An adaptation that can't be saved
// any more is left alone and said why, one that fails by its code.
func toolApplyCarryOver(ctx context.Context, in ApplyCarryOverInput) (*CarriedOverPayload, error) {
	st := getRequestState(ctx)
	if st.drift == nil {
		return nil, assistantkit.Refused("carrying a change over isn't available")
	}
	emit(st.onEvent, SSEEventCarryOverStarted, CountEventPayload{Total: len(in.Items)})
	out := &CarriedOverPayload{Saved: []CarriedOverPost{}, Skipped: []CarrySkip{}, Failed: []CarryFailure{}}
	for _, it := range in.Items {
		number, err := st.drift.ApplyCarryOver(ctx, it.PostID, it.Content, it.ToVersionID, it.BaseDigest, st.actor)
		if reason, ok := carrySkipOf(err); ok {
			out.Skipped = append(out.Skipped, CarrySkip{PostID: it.PostID, Reason: reason})
			continue
		}
		if err != nil {
			slog.WarnContext(ctx, "save a carried-over change failed", logging.AttrComponent, logComponent, "post_id", it.PostID, logging.AttrError, err)
			out.Failed = append(out.Failed, CarryFailure{PostID: it.PostID, Code: carryFailureOf(err)})
			continue
		}
		out.Saved = append(out.Saved, CarriedOverPost{PostID: it.PostID, VersionNumber: number})
	}
	out.MarkPartial(len(out.Saved), carryNotMade(out.Skipped, out.Failed), "")
	out.Step = postsStep(len(out.Saved))
	st.carriedOver = out
	return out, nil
}

// carryNotMade is every item a save left undone, each by its code: those it
// skipped, then those that failed.
func carryNotMade(skipped []CarrySkip, failed []CarryFailure) []assistantkit.NotMade {
	out := make([]assistantkit.NotMade, 0, len(skipped)+len(failed))
	for _, s := range skipped {
		out = append(out, assistantkit.NotMade{ID: s.PostID, Reason: s.Reason})
	}
	for _, f := range failed {
		out = append(out, assistantkit.NotMade{ID: f.PostID, Reason: f.Code})
	}
	return out
}

// retryCarryOver offers again the items a save failed on; the ones it left
// alone on purpose stay out.
func retryCarryOver(in ApplyCarryOverInput, out *CarriedOverPayload) (ApplyCarryOverInput, []assistantkit.NotMade, int, bool) {
	retry := ApplyCarryOverInput{PostID: in.PostID}
	for _, it := range in.Items {
		if slices.ContainsFunc(out.Failed, func(f CarryFailure) bool { return f.PostID == it.PostID }) {
			retry.Items = append(retry.Items, it)
		}
	}
	return retry, out.NotMade, out.Made, len(retry.Items) > 0
}
