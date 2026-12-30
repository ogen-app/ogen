package post_assistant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/connhealth"
	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/domain/platforms"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/kernel/textgist"
	"github.com/ogen-app/ogen/src/kernel/usage"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/adapt"
	"github.com/ogen-app/ogen/src/usecase/post_actions/threadsplit"
)

// Why an account is left out of an adapt offer.
const (
	adaptSkipInPiece     = "account_already_in_piece"
	adaptSkipReconnect   = "reconnect"
	adaptSkipUnavailable = "platform_unavailable"
	adaptSkipNoImage     = "no_source_image"
)

// AdaptPostInput is the input for the adaptPost tool.
type AdaptPostInput struct {
	Targets  []AdaptTargetInput `json:"targets,omitempty" jsonschema:"description=The platforms, and accounts, the user named. Omit for every connected account on the campaign's platforms that has no adaptation yet."`
	Schedule string             `json:"schedule,omitempty" jsonschema:"description=spread (the default) puts one a day after the original at the campaign's time; same_time gives each the original's date; unscheduled leaves them without a date.,enum=spread,enum=same_time,enum=unscheduled"`
}

// AdaptTargetInput is a platform the user named, and optionally one of its
// accounts.
type AdaptTargetInput struct {
	Platform string `json:"platform" jsonschema:"description=The platform's name or id, e.g. LinkedIn."`
	Account  string `json:"account,omitempty" jsonschema:"description=The account's name or handle when the user named one. Omit for every connected account on the platform."`
}

// CreateAdaptationsInput is what a confirmed adapt offer creates: drafts
// written from the original sourcePostId while its text was sourceDigest.
type CreateAdaptationsInput struct {
	// PostID binds the offer to the post it was made on.
	PostID       string       `json:"postId,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
	SourcePostID string       `json:"sourcePostId"`
	SourceDigest string       `json:"sourceDigest"`
	Drafts       []AdaptDraft `json:"drafts"`
	// Skipped and Failed are the offer's kept rows, so a card made afresh
	// repeats the ones still true. Creating ignores them.
	Skipped []AdaptSkip    `json:"skipped,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
	Failed  []AdaptFailure `json:"failed,omitempty" jsonschema:"description=Leave empty: the server fills it in."`
}

// AdaptDraft is one offered draft. ScheduledAt is RFC 3339, empty when it
// isn't scheduled; Parts and Note are as on its card row, so a card made
// afresh shows them too.
type AdaptDraft struct {
	PlatformID      string `json:"platformId"`
	SocialAccountID string `json:"socialAccountId"`
	PostType        string `json:"postType"`
	ScheduledAt     string `json:"scheduledAt,omitempty"`
	Content         string `json:"content"`
	Parts           int    `json:"parts,omitempty"`
	Note            string `json:"note,omitempty"`
}

// adaptCandidate is an account, on a platform, the original could be adapted
// for; account is nil for a platform the user named with no account
// connected.
type adaptCandidate struct {
	platform *models.Platform
	account  *models.SocialAccount
}

func (c adaptCandidate) accountID() string {
	if c.account == nil {
		return ""
	}
	return c.account.ID
}

func (c adaptCandidate) key() string { return piece.AccountKey(c.accountID(), c.platform.ID) }

// toolAdaptPost writes the original's copy for each account that has no
// adaptation yet, picks each one's time, and offers the drafts to create.
// Nothing is created.
func toolAdaptPost(ctx context.Context, in AdaptPostInput) (*AdaptPlanPayload, error) {
	st := getRequestState(ctx)
	if st.adaptSvc == nil {
		return nil, assistantkit.Refused("adapting to other platforms isn't available")
	}
	source, err := st.adaptSource(ctx)
	if err != nil {
		return nil, err
	}
	campaign, err := st.repos.Campaigns.GetByID(ctx, source.CampaignID)
	if err != nil {
		return nil, writeErr(err, "load the campaign")
	}
	accounts, err := st.connectedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	cands, err := st.adaptCandidates(campaign, accounts, in.Targets)
	if err != nil {
		return nil, err
	}
	media := st.sourceMedia(ctx, source.ID)
	offered, skipped := classifyCandidates(source, cands, media, time.Now())
	if len(offered) > adapt.MaxTargets {
		names := make([]string, len(offered))
		for i, c := range offered {
			names[i] = candidateName(c)
		}
		return nil, assistantkit.Refused(fmt.Sprintf("that's %d accounts, and at most %d are written at once; ask which ones", len(offered), adapt.MaxTargets), names...)
	}
	if len(offered) == 0 {
		return nil, assistantkit.RefusedCode("no_targets", "there is no account left to adapt this post for"+adaptSkipNote(skipped))
	}
	schedule := cmp.Or(in.Schedule, adapt.ScheduleSpread)
	emit(st.onEvent, SSEEventAdaptPlanStarted, AdaptPlanStartedEventPayload{SourcePostID: source.ID, Total: len(offered), Skipped: len(skipped)})

	targets := make([]adapt.Target, len(offered))
	for i, c := range offered {
		targets[i] = adapt.Target{PlatformID: c.platform.ID, SocialAccountID: c.accountID()}
	}
	var mu sync.Mutex
	done := 0
	res, err := st.adaptSvc.Adapt(ctx, source.ID, adapt.Input{
		Targets: targets, Mode: adapt.ModeRewrite, Schedule: schedule, DryRun: true, Actor: st.actor,
		Progress: func(r adapt.TargetResult) {
			mu.Lock()
			done++
			n := done
			mu.Unlock()
			emit(st.onEvent, SSEEventAdaptDraftWritten, AdaptDraftWrittenEventPayload{PlatformID: r.Target.PlatformID,
				SocialAccountID: r.Target.SocialAccountID, Done: n, Total: len(targets), OK: r.Code == ""})
		},
	})
	if err != nil {
		return nil, adaptRefusal(err)
	}
	plan, args, err := st.adaptPlanOf(source, campaign, offered, skipped, schedule, media, res)
	if err != nil {
		return nil, err
	}
	if len(args.Drafts) > 0 {
		plan.ProposalID, err = assistantkit.Offer(ctx, assistantkit.Proposal{Tool: "createAdaptations", Args: args,
			Summary: adaptSummary(len(args.Drafts)), Card: adaptCard(plan)})
		if err != nil {
			return nil, fmt.Errorf("offer the drafts: %w", err)
		}
	}
	plan.Step = draftsStep(len(args.Drafts))
	st.adaptPlan = plan
	return plan, nil
}

// draftsStep is a step that wrote or created n drafts; nil for none, so its
// line keeps the tool's plain label.
func draftsStep(n int) *assistantkit.Step {
	if n == 0 {
		return nil
	}
	return &assistantkit.Step{Drafts: n}
}

// postsStep is a step that changed or saved n posts; nil for none.
func postsStep(n int) *assistantkit.Step {
	if n == 0 {
		return nil
	}
	return &assistantkit.Step{Posts: n}
}

// adaptSource is the turn's post's original: the post itself when it is the
// original or in no set.
func (st *requestState) adaptSource(ctx context.Context) (*models.Post, error) {
	post, err := st.repos.Posts.GetByID(ctx, st.postID)
	if err != nil {
		return nil, writeErr(err, "load post")
	}
	if post.Piece == nil || post.Piece.IsOriginal {
		return post, nil
	}
	original, err := st.repos.Posts.GetByID(ctx, post.Piece.OriginalPostID)
	if err != nil {
		return nil, writeErr(err, "load the original")
	}
	return original, nil
}

// connectedAccounts are the workspace's connected accounts; none without a
// profile.
func (st *requestState) connectedAccounts(ctx context.Context) ([]models.SocialAccount, error) {
	if st.repos.Accounts == nil || st.profileID == nil {
		return nil, nil
	}
	profile, err := st.profileID(ctx)
	if err != nil || profile == "" {
		return nil, nil //nolint:nilerr // no profile yet: no account is connected
	}
	accounts, err := st.repos.Accounts.ListActive(ctx, profile)
	if err != nil {
		return nil, fmt.Errorf("read the connected accounts: %w", err)
	}
	return accounts, nil
}

// adaptCandidates are the accounts to adapt for: those on the platforms the
// user named (the one they named there, else every one, else the platform
// with no account), or every connected account on the campaign's platforms.
func (st *requestState) adaptCandidates(campaign *models.Campaign, accounts []models.SocialAccount, named []AdaptTargetInput) ([]adaptCandidate, error) {
	var out []adaptCandidate
	add := func(c adaptCandidate) {
		if !slices.ContainsFunc(out, func(o adaptCandidate) bool { return o.key() == c.key() }) {
			out = append(out, c)
		}
	}
	if len(named) == 0 {
		for _, tp := range campaign.TargetPlatforms {
			p := st.platformByID(tp.ID)
			if p == nil {
				continue
			}
			for i := range accounts {
				if accounts[i].Platform == p.ZernioID {
					add(adaptCandidate{platform: p, account: &accounts[i]})
				}
			}
		}
		return out, nil
	}
	for _, t := range named {
		id, err := resolvePlatform(st.platforms, t.Platform)
		if err != nil {
			return nil, err
		}
		p := st.platformByID(id)
		var on []*models.SocialAccount
		for i := range accounts {
			if accounts[i].Platform == p.ZernioID && (t.Account == "" || namesAccount(accounts[i], t.Account)) {
				on = append(on, &accounts[i])
			}
		}
		switch {
		case len(on) == 0 && t.Account != "":
			return nil, assistantkit.Refused(fmt.Sprintf("no connected %s account is called %q", p.Name, t.Account), accountsOn(accounts, p)...)
		case len(on) == 0:
			add(adaptCandidate{platform: p})
		}
		for _, a := range on {
			add(adaptCandidate{platform: p, account: a})
		}
	}
	return out, nil
}

// namesAccount reports whether name is a's id, handle or display name.
func namesAccount(a models.SocialAccount, name string) bool {
	name = strings.TrimPrefix(strings.TrimSpace(name), "@")
	return a.ID == name || strings.EqualFold(strings.TrimPrefix(a.Username, "@"), name) || strings.EqualFold(a.DisplayName, name)
}

// accountsOn names the connected accounts on p.
func accountsOn(accounts []models.SocialAccount, p *models.Platform) []string {
	var names []string
	for _, a := range accounts {
		if a.Platform == p.ZernioID {
			names = append(names, accountName(a))
		}
	}
	return names
}

// classifyCandidates splits cands into the ones to offer and the ones left
// out, with why: an account that already has a post in source's set, one
// that needs reconnecting, a platform switched off, or Pinterest while
// source, whose attachments media counts, has nothing to pin.
func classifyCandidates(source *models.Post, cands []adaptCandidate, media map[string]int, now time.Time) ([]adaptCandidate, []AdaptSkip) {
	taken := map[string]bool{piece.AccountKey(source.SocialAccountID, source.PlatformID): true}
	if source.Piece != nil {
		for _, m := range source.Piece.Members {
			taken[piece.AccountKey(m.SocialAccountID, m.PlatformID)] = true
		}
	}
	var offered []adaptCandidate
	skipped := []AdaptSkip{}
	for _, c := range cands {
		code := ""
		switch {
		case !c.platform.Enabled:
			code = adaptSkipUnavailable
		case taken[c.key()]:
			code = adaptSkipInPiece
		case c.account != nil && connhealth.Stage(connhealth.FromAccount(*c.account), now, 0) == connhealth.StageActionRequired:
			code = adaptSkipReconnect
		case nothingToPin(c.platform, media):
			code = adaptSkipNoImage
		default:
			offered = append(offered, c)
			continue
		}
		skipped = append(skipped, AdaptSkip{PlatformID: c.platform.ID, PlatformName: c.platform.Name, SocialAccountID: c.accountID(),
			AccountName: candidateAccount(c), Code: code})
	}
	return offered, skipped
}

// nothingToPin reports whether p is Pinterest and media, read, holds no
// image or video: every pin needs one, so no draft is written for it.
func nothingToPin(p *models.Platform, media map[string]int) bool {
	return p != nil && p.ZernioID == platforms.ZernioPinterest && media != nil && media[platforms.KindImage]+media[platforms.KindVideo] == 0
}

func candidateAccount(c adaptCandidate) string {
	if c.account == nil {
		return ""
	}
	return accountName(*c.account)
}

// candidateName is a candidate in words: its platform and account.
func candidateName(c adaptCandidate) string {
	if a := candidateAccount(c); a != "" {
		return c.platform.Name + " (" + a + ")"
	}
	return c.platform.Name
}

// adaptSkipNote lists the accounts left out, for a refusal.
func adaptSkipNote(skipped []AdaptSkip) string {
	if len(skipped) == 0 {
		return ""
	}
	parts := make([]string, len(skipped))
	for i, s := range skipped {
		parts[i] = strings.TrimSpace(s.PlatformName+" "+s.AccountName) + " " + adaptSkipWords(s.Code)
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

// adaptSkipWords is why an account is left out, in words.
func adaptSkipWords(code string) string {
	switch code {
	case adaptSkipInPiece:
		return "already has an adaptation"
	case adaptSkipReconnect:
		return "needs reconnecting"
	case adaptSkipNoImage:
		return "has no image on the original yet"
	}
	return "isn't available in this workspace"
}

// adaptRefusal is an adapt request refused as a whole, as the model reads
// it.
func adaptRefusal(err error) error {
	if e, ok := errors.AsType[*adapt.Error](err); ok {
		return assistantkit.RefusedCode(e.Code, e.Msg)
	}
	if _, ok := errors.AsType[*usage.LimitExceededError](err); ok {
		return assistantkit.RefusedCode(adapt.CodeUsageLimit, "the workspace has reached its AI spending limit, so nothing was written")
	}
	switch {
	case errors.Is(err, adapt.ErrWriterUnavailable):
		return assistantkit.Refused("writing for other platforms isn't available right now")
	case errors.Is(err, adapt.ErrPostNotFound):
		return assistantkit.Refused(postRemoved)
	}
	return err
}

// adaptPlanOf is the offer of res's drafts, and the call that creates them;
// media counts the original's attachments. It refuses when every target
// failed on the spending limit.
func (st *requestState) adaptPlanOf(source *models.Post, campaign *models.Campaign, offered []adaptCandidate, skipped []AdaptSkip, schedule string, media map[string]int, res *adapt.Result) (*AdaptPlanPayload, CreateAdaptationsInput, error) {
	plan := &AdaptPlanPayload{SourcePostID: source.ID, SourceDigest: piece.TextDigest(source.Content), Schedule: schedule,
		Targets: []AdaptTarget{}, Skipped: skipped, Failed: []AdaptFailure{}}
	args := CreateAdaptationsInput{PostID: st.postID, SourcePostID: source.ID, SourceDigest: plan.SourceDigest}
	for _, f := range res.Failed {
		plan.Failed = append(plan.Failed, AdaptFailure{PlatformID: f.Target.PlatformID, SocialAccountID: f.Target.SocialAccountID, Code: f.Code})
	}
	if len(res.Drafts) == 0 && len(plan.Failed) > 0 && !slices.ContainsFunc(plan.Failed, func(f AdaptFailure) bool { return f.Code != adapt.CodeUsageLimit }) {
		return nil, args, assistantkit.RefusedCode(adapt.CodeUsageLimit, "the workspace has reached its AI spending limit, so nothing was written")
	}
	for _, d := range res.Drafts {
		i := slices.IndexFunc(offered, func(c adaptCandidate) bool {
			return c.key() == piece.AccountKey(d.Target.SocialAccountID, d.Target.PlatformID)
		})
		if i < 0 {
			continue
		}
		c := offered[i]
		t := AdaptTarget{PlatformID: c.platform.ID, PlatformName: c.platform.Name, SocialAccountID: c.accountID(), AccountName: candidateAccount(c),
			PostType: d.Target.PostType, Preview: preview(d.Content), Chars: utf8.RuneCountInString(d.Content), Parts: len(d.ThreadSegments),
			Note: adaptNote(c, d.Target.PostType, media, campaign)}
		draft := AdaptDraft{PlatformID: t.PlatformID, SocialAccountID: t.SocialAccountID, PostType: t.PostType, Content: d.Content, Parts: t.Parts, Note: t.Note}
		if d.ScheduledAt != nil {
			t.ScheduledAt = new(d.ScheduledAt.UTC().Format(time.RFC3339))
			draft.ScheduledAt = *t.ScheduledAt
		}
		plan.Targets = append(plan.Targets, t)
		args.Drafts = append(args.Drafts, draft)
	}
	args.Skipped, args.Failed = plan.Skipped, plan.Failed
	return plan, args, nil
}

// preview is the start of a copy, without Markdown or thread breaks.
func preview(content string) string {
	return textgist.Clean(threadsplit.JoinBody(content))
}

// sourceMedia is how many images and videos the original carries; nil when
// they can't be read, which counts none but skips nothing for want of them.
func (st *requestState) sourceMedia(ctx context.Context, postID string) map[string]int {
	if st.repos.Attachments == nil {
		return nil
	}
	atts, err := st.repos.Attachments.ListByPostID(ctx, postID)
	if err != nil {
		return nil
	}
	out := map[string]int{}
	for _, a := range atts {
		out[platforms.AttachmentKind(a.MimeType)]++
	}
	return out
}

// adaptNote is the constraint the user should know of on a draft for c of
// postType: media its type needs that the original lacks, a Pinterest
// account with no default board, or Telegram's caption limit.
func adaptNote(c adaptCandidate, postType string, media map[string]int, campaign *models.Campaign) string {
	if rule, ok := platforms.RuleFor(postType); ok && rule.MinAttachments > 0 {
		images, videos := media[platforms.KindImage], media[platforms.KindVideo]
		takesImages, takesVideos := slices.Contains(rule.AllowedKinds, platforms.KindImage), slices.Contains(rule.AllowedKinds, platforms.KindVideo)
		have := 0
		if takesImages {
			have += images
		}
		if takesVideos {
			have += videos
		}
		if have < rule.MinAttachments {
			if takesImages {
				return assistantkit.CardNoteNeedsImage
			}
			return assistantkit.CardNoteNeedsVideo
		}
	}
	switch c.platform.ZernioID {
	case platforms.ZernioPinterest:
		if c.account != nil && campaign.PlatformOptions(c.platform.ID).DefaultBoards[c.account.ID] == "" {
			return assistantkit.CardNoteBoardRequired
		}
	case platforms.ZernioTelegram:
		if media[platforms.KindImage]+media[platforms.KindVideo] > 0 {
			return assistantkit.CardNoteCaptionLimit
		}
	}
	return ""
}

// adaptSummary describes an adapt offer.
func adaptSummary(n int) string {
	return "Create " + countOf(n, "draft", "drafts") + " adapted from the original"
}

// adaptCard is an adapt offer's card: an adaptation row per draft, then the
// accounts left out and the drafts that couldn't be written.
func adaptCard(plan *AdaptPlanPayload) *assistantkit.Card {
	c := &assistantkit.Card{Verb: "Create " + countOf(len(plan.Targets), "draft", "drafts"), Action: assistantkit.CardActionAdapt, Count: len(plan.Targets)}
	for _, t := range plan.Targets {
		a := assistantkit.CardAdaptation{PlatformID: t.PlatformID, SocialAccountID: t.SocialAccountID, AccountName: t.AccountName,
			PostType: t.PostType, Parts: t.Parts, Preview: t.Preview, Note: t.Note}
		if t.ScheduledAt != nil {
			a.ScheduledAt = *t.ScheduledAt
		}
		c.Rows = append(c.Rows, assistantkit.CardRow{Kind: assistantkit.CardRowAdaptation, Label: piece.AccountKey(t.SocialAccountID, t.PlatformID),
			Value: strings.TrimSpace(t.PlatformName + " " + t.AccountName), Note: t.Preview, Adaptation: &a})
	}
	for _, s := range plan.Skipped {
		c.Rows = append(c.Rows, assistantkit.CardRow{Kind: assistantkit.CardRowKept, Label: piece.AccountKey(s.SocialAccountID, s.PlatformID),
			Value: strings.TrimSpace(s.PlatformName + " " + s.AccountName), Note: adaptSkipWords(s.Code),
			Skip: &assistantkit.CardSkip{Code: s.Code, PlatformID: s.PlatformID, SocialAccountID: s.SocialAccountID}})
	}
	for _, f := range plan.Failed {
		c.Rows = append(c.Rows, assistantkit.CardRow{Kind: assistantkit.CardRowKept, Label: piece.AccountKey(f.SocialAccountID, f.PlatformID),
			Value: "Not written", Note: "the draft couldn't be written (" + f.Code + ")",
			Skip: &assistantkit.CardSkip{Code: f.Code, PlatformID: f.PlatformID, SocialAccountID: f.SocialAccountID}})
	}
	return c
}

// adaptGate checks a confirmed adapt offer again: nothing is created once
// the original's text changed, and a draft whose account joined the set or
// was disconnected meanwhile is dropped, the rest offered afresh with the
// kept rows still true.
var adaptGate = assistantkit.Gate[CreateAdaptationsInput]{
	Recheck: adaptStillHolds,
	Summary: func(in CreateAdaptationsInput) string { return adaptSummary(len(in.Drafts)) },
	Card: func(ctx context.Context, in CreateAdaptationsInput) *assistantkit.Card {
		st, ok := requestStateFrom(ctx)
		if !ok {
			return nil
		}
		return adaptCard(st.planOfDrafts(ctx, in))
	},
}

// planOfDrafts is the offer of in's drafts as a plan, with its kept rows,
// for a card made afresh.
func (st *requestState) planOfDrafts(ctx context.Context, in CreateAdaptationsInput) *AdaptPlanPayload {
	accounts, _ := st.connectedAccounts(ctx)
	plan := &AdaptPlanPayload{SourcePostID: in.SourcePostID, SourceDigest: in.SourceDigest, Targets: []AdaptTarget{}, Skipped: in.Skipped, Failed: in.Failed}
	for _, d := range in.Drafts {
		t := AdaptTarget{PlatformID: d.PlatformID, PlatformName: platformName(st.platforms, d.PlatformID), SocialAccountID: d.SocialAccountID,
			PostType: d.PostType, Preview: preview(d.Content), Chars: utf8.RuneCountInString(d.Content), Parts: d.Parts, Note: d.Note}
		if i := slices.IndexFunc(accounts, func(a models.SocialAccount) bool { return a.ID == d.SocialAccountID }); i >= 0 {
			t.AccountName = accountName(accounts[i])
		}
		if d.ScheduledAt != "" {
			t.ScheduledAt = new(d.ScheduledAt)
		}
		plan.Targets = append(plan.Targets, t)
	}
	return plan
}

// adaptStillHolds is in without the drafts whose account joined the
// original's set or was disconnected since the offer, with what changed. A
// change to the original's text, or another post made the original,
// refuses it all.
func adaptStillHolds(ctx context.Context, in CreateAdaptationsInput) (CreateAdaptationsInput, []assistantkit.Change, error) {
	st := getRequestState(ctx)
	source, err := st.repos.Posts.GetByID(ctx, in.SourcePostID)
	if err != nil {
		return in, nil, writeErr(err, "load the original")
	}
	if source.Piece != nil && !source.Piece.IsOriginal {
		return in, []assistantkit.Change{{Reason: "another post was made the original since these were written", Code: assistantkit.ChangeOther}},
			assistantkit.Refused("another post was made the original since these were written; ask again to write them from it")
	}
	if piece.TextDigest(source.Content) != in.SourceDigest {
		return in, []assistantkit.Change{{Reason: "the original changed since these were written", Code: assistantkit.ChangeOther}},
			assistantkit.Refused("the original changed since these were written; ask again to write them from its new text")
	}
	accounts, err := st.connectedAccounts(ctx)
	if err != nil {
		return in, nil, err
	}
	taken := map[string]bool{piece.AccountKey(source.SocialAccountID, source.PlatformID): true}
	if source.Piece != nil {
		for _, m := range source.Piece.Members {
			taken[piece.AccountKey(m.SocialAccountID, m.PlatformID)] = true
		}
	}
	fresh := in
	fresh.Drafts = nil
	var changes []assistantkit.Change
	var joined []AdaptDraft
	for _, d := range in.Drafts {
		name := platformName(st.platforms, d.PlatformID)
		switch {
		case d.SocialAccountID != "" && !slices.ContainsFunc(accounts, func(a models.SocialAccount) bool { return a.ID == d.SocialAccountID }):
			changes = append(changes, assistantkit.Change{Reason: "the " + name + " account was disconnected", Code: assistantkit.ChangeOther, Item: "post", Count: 1})
		case taken[piece.AccountKey(d.SocialAccountID, d.PlatformID)]:
			changes = append(changes, assistantkit.Change{Reason: "the " + name + " account got an adaptation meanwhile", Code: assistantkit.ChangeOther, Item: "post", Count: 1})
			joined = append(joined, d)
		default:
			fresh.Drafts = append(fresh.Drafts, d)
		}
	}
	if len(fresh.Drafts) == 0 {
		return in, changes, assistantkit.Refused("none of the drafts can be created any more")
	}
	if len(changes) > 0 {
		fresh.Skipped, fresh.Failed = st.adaptKeptNow(in, joined, taken, accounts, st.sourceMedia(ctx, source.ID), time.Now())
	}
	return fresh, changes, nil
}

// adaptKeptNow is an offer's skips and failures as they hold now, given the
// accounts in the original's set (taken), those connected and the
// original's media, then a skip for each draft whose account joined the set.
// A skip is classified again as classifyCandidates would; one that no longer
// holds, or whose account was disconnected, is dropped. A failure whose
// account joined the set is a skip for that; one whose account was
// disconnected is dropped.
func (st *requestState) adaptKeptNow(in CreateAdaptationsInput, joined []AdaptDraft, taken map[string]bool, accounts []models.SocialAccount, media map[string]int, now time.Time) ([]AdaptSkip, []AdaptFailure) {
	find := func(id string) *models.SocialAccount {
		if i := slices.IndexFunc(accounts, func(a models.SocialAccount) bool { return a.ID == id }); i >= 0 {
			return &accounts[i]
		}
		return nil
	}
	var skipped []AdaptSkip
	for _, s := range in.Skipped {
		a, p := find(s.SocialAccountID), st.platformByID(s.PlatformID)
		switch {
		case s.SocialAccountID != "" && a == nil:
			continue
		case p == nil || !p.Enabled:
			s.Code = adaptSkipUnavailable
		case taken[piece.AccountKey(s.SocialAccountID, s.PlatformID)]:
			s.Code = adaptSkipInPiece
		case a != nil && connhealth.Stage(connhealth.FromAccount(*a), now, 0) == connhealth.StageActionRequired:
			s.Code = adaptSkipReconnect
		case nothingToPin(p, media):
			s.Code = adaptSkipNoImage
		default:
			continue
		}
		skipped = append(skipped, s)
	}
	var failed []AdaptFailure
	for _, f := range in.Failed {
		a := find(f.SocialAccountID)
		switch {
		case f.SocialAccountID != "" && a == nil:
			// Disconnected: no longer one to adapt for.
		case taken[piece.AccountKey(f.SocialAccountID, f.PlatformID)]:
			skipped = append(skipped, st.adaptSkipFor(f.PlatformID, f.SocialAccountID, a, adaptSkipInPiece))
		default:
			failed = append(failed, f)
		}
	}
	for _, d := range joined {
		skipped = append(skipped, st.adaptSkipFor(d.PlatformID, d.SocialAccountID, find(d.SocialAccountID), adaptSkipInPiece))
	}
	return skipped, failed
}

// adaptSkipFor is a skip with code of account accountID on platformID,
// named from a when it is connected.
func (st *requestState) adaptSkipFor(platformID, accountID string, a *models.SocialAccount, code string) AdaptSkip {
	s := AdaptSkip{PlatformID: platformID, PlatformName: platformName(st.platforms, platformID), SocialAccountID: accountID, Code: code}
	if a != nil {
		s.AccountName = accountName(*a)
	}
	return s
}

// toolCreateAdaptations creates exactly the offered drafts, in the
// original's set, with no model call.
func toolCreateAdaptations(ctx context.Context, in CreateAdaptationsInput) (*AdaptationsPayload, error) {
	st := getRequestState(ctx)
	if st.adaptSvc == nil {
		return nil, assistantkit.Refused("adapting to other platforms isn't available")
	}
	drafts := make([]adapt.Draft, len(in.Drafts))
	for i, d := range in.Drafts {
		drafts[i] = adapt.Draft{Target: adapt.Target{PlatformID: d.PlatformID, PostType: d.PostType, SocialAccountID: d.SocialAccountID}, Content: d.Content}
		if d.ScheduledAt != "" {
			at, err := time.Parse(time.RFC3339, d.ScheduledAt)
			if err != nil {
				return nil, fmt.Errorf("draft %d's date: %w", i, err)
			}
			drafts[i].ScheduledAt = &at
		}
	}
	emit(st.onEvent, SSEEventAdaptStarted, CountEventPayload{Total: len(drafts)})
	var mu sync.Mutex
	done := 0
	res, err := st.adaptSvc.Adapt(ctx, in.SourcePostID, adapt.Input{
		Drafts: drafts, Actor: st.actor, Original: in.SourcePostID, OriginalDigest: in.SourceDigest,
		Progress: func(r adapt.TargetResult) {
			if r.Post == nil {
				return
			}
			mu.Lock()
			done++
			n := done
			mu.Unlock()
			emit(st.onEvent, SSEEventAdaptDraftCreated, AdaptDraftCreatedEventPayload{Post: adaptedPost(r.Post), Done: n, Total: len(drafts)})
		},
	})
	if err != nil {
		return nil, adaptRefusal(err)
	}
	out := &AdaptationsPayload{Posts: []AdaptedPost{}, Failed: []AdaptFailure{}}
	for _, p := range res.Posts {
		out.Posts = append(out.Posts, adaptedPost(p))
	}
	var notMade []assistantkit.NotMade
	for _, f := range res.Failed {
		out.Failed = append(out.Failed, AdaptFailure{PlatformID: f.Target.PlatformID, SocialAccountID: f.Target.SocialAccountID, Code: f.Code})
		notMade = append(notMade, assistantkit.NotMade{ID: piece.AccountKey(f.Target.SocialAccountID, f.Target.PlatformID),
			Platform: platformName(st.platforms, f.Target.PlatformID), Reason: f.Code})
	}
	out.MarkPartial(len(out.Posts), notMade, "")
	out.Step = draftsStep(len(out.Posts))
	st.adaptations = out
	return out, nil
}

// adaptedPost is p as the adapt results show it.
func adaptedPost(p *models.Post) AdaptedPost {
	a := AdaptedPost{PostID: p.ID, CampaignID: p.CampaignID, Title: p.Title, PlatformID: p.PlatformID,
		SocialAccountID: p.SocialAccountID, PostType: p.PlatformPostType, Status: string(p.Status)}
	if p.ScheduledAt != nil {
		a.ScheduledAt = new(p.ScheduledAt.UTC().Format(time.RFC3339))
	}
	return a
}

// retryAdaptations offers again the drafts that failed for a reason a retry
// can clear: a timeout or an internal error. A draft whose account joined
// the set, or whose original changed, stays out.
func retryAdaptations(in CreateAdaptationsInput, out *AdaptationsPayload) (CreateAdaptationsInput, []assistantkit.NotMade, int, bool) {
	retry := in
	retry.Drafts, retry.Skipped, retry.Failed = nil, nil, nil
	for _, f := range out.Failed {
		if f.Code != adapt.CodeTimeout && f.Code != adapt.CodeInternal {
			continue
		}
		if i := slices.IndexFunc(in.Drafts, func(d AdaptDraft) bool {
			return d.PlatformID == f.PlatformID && d.SocialAccountID == f.SocialAccountID
		}); i >= 0 {
			retry.Drafts = append(retry.Drafts, in.Drafts[i])
		}
	}
	return retry, out.NotMade, out.Made, len(retry.Drafts) > 0
}
