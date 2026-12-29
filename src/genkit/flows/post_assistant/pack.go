package post_assistant

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"text/template"
	"time"

	"github.com/firebase/genkit/go/genkit"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/genkit/flows/assistant"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/flowkit"
	"github.com/ogen-app/ogen/src/infra/eventhub"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/kernel/textdiff"
	"github.com/ogen-app/ogen/src/usecase/notify"
)

// PackName is the post pack's name.
const PackName = "post"

const logComponent = "genkit.post_pack"

//go:embed prompts/post_assistant.tmpl
var promptFS embed.FS

// emit calls onEvent when it is non-nil.
func emit(onEvent OnEventFunc, name SSEEventKind, data any) {
	if onEvent != nil {
		onEvent(name, data)
	}
}

// prompts holds the pack's rules, the writer's instructions and the
// template of the per-turn post block.
type prompts struct {
	rules   string
	writer  string
	context *template.Template
}

func loadPrompts() (*prompts, error) {
	raw, err := promptFS.ReadFile("prompts/post_assistant.tmpl")
	if err != nil {
		return nil, fmt.Errorf("load post_assistant.tmpl: %w", err)
	}
	tmpl, err := template.New("post_assistant").Parse(string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse post_assistant.tmpl: %w", err)
	}
	rulesTmpl, writerTmpl, contextTmpl := tmpl.Lookup("rules"), tmpl.Lookup("writer"), tmpl.Lookup("context")
	if rulesTmpl == nil || writerTmpl == nil || contextTmpl == nil {
		return nil, fmt.Errorf(`post_assistant.tmpl must define the "rules", "writer" and "context" blocks`)
	}
	rules, err := flowkit.RenderTemplate(rulesTmpl, nil)
	if err != nil {
		return nil, fmt.Errorf("render post rules: %w", err)
	}
	writer, err := flowkit.RenderTemplate(writerTmpl, nil)
	if err != nil {
		return nil, fmt.Errorf("render writer instructions: %w", err)
	}
	return &prompts{rules: rules, writer: strings.TrimSpace(writer), context: contextTmpl}, nil
}

// NewPack is the post pack: editing one post — its copy, through a capable
// writer behind editPost, its notes, versions, clones and schedule — and
// answering from its assets. It works on the thread's post, or the one in
// focus.
func NewPack(g *genkit.Genkit, cfg PostAssistantFlowConfig, repos PostAssistantRepos) (assistant.Pack, error) {
	p, err := loadPrompts()
	if err != nil {
		return assistant.Pack{}, err
	}
	return assistant.Pack{
		Name:         PackName,
		Summary:      "edit one post's copy, add notes to it, restore its versions, clone it to another platform or adapt it to several, carry its edits over to its adaptations, schedule it, say how it did on every platform, and answer from its assets",
		Scopes:       []models.AssistantScopeKind{models.AssistantScopePost},
		Instructions: p.rules,
		Define: func(g *genkit.Genkit) ([]assistantkit.Spec, error) {
			return defineTools(g), nil
		},
		Begin: func(ctx context.Context, t assistant.Turn) (context.Context, string, error) {
			return begin(ctx, g, cfg, repos, p, t)
		},
		End: end,
	}, nil
}

// begin loads the turn's post and readies its tools; the block is the post,
// its campaign, notes, versions and assets, and when it can be scheduled.
func begin(ctx context.Context, g *genkit.Genkit, cfg PostAssistantFlowConfig, repos PostAssistantRepos, p *prompts, t assistant.Turn) (context.Context, string, error) {
	id := t.Subject(models.AssistantScopePost)
	if id == "" {
		return nil, "", assistantkit.Refused("this message isn't about one post; open the post or select just that one on the list, or ask the user which one")
	}
	return beginOn(ctx, g, cfg, repos, p, id, true)
}

// beginOn starts the pack's state on post id. With saveInitial the post's
// first version is saved before anything can change it; a writer that only
// reads the post (a copy for another platform, a carried-over proposal)
// leaves its history alone.
func beginOn(ctx context.Context, g *genkit.Genkit, cfg PostAssistantFlowConfig, repos PostAssistantRepos, p *prompts, id string, saveInitial bool) (context.Context, string, error) {
	post, err := repos.Posts.GetByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", assistantkit.Refused("that post no longer exists")
	}
	if err != nil {
		return nil, "", fmt.Errorf("load post: %w", err)
	}
	if saveInitial {
		if err := ensureInitialVersion(ctx, repos, post); err != nil {
			return nil, "", err
		}
	}
	actx, err := assembleContextCached(ctx, post, repos, p.context)
	if err != nil {
		return nil, "", fmt.Errorf("assemble post context: %w", err)
	}
	st := &requestState{
		postID:          post.ID,
		postStatus:      post.Status,
		assetIDs:        post.UsedAssetIDs,
		repos:           repos,
		embedder:        cfg.Embedder,
		cloneSvc:        cfg.CloneService,
		threadSplit:     cfg.ThreadSplit,
		restoreSvc:      cfg.RestoreService,
		scheduleSvc:     cfg.ScheduleService,
		noteSvc:         cfg.NoteService,
		adaptSvc:        cfg.Adapt,
		drift:           cfg.Drift,
		pieceStats:      cfg.PieceStats,
		profileID:       cfg.ProfileID,
		qualityAuto:     cfg.QualityAuto,
		hub:             cfg.Hub,
		owner:           post.CreatedBy,
		tenant:          post.TenantID,
		notifier:        cfg.Notifier,
		actor:           post.CreatedBy,
		platforms:       loadPlatforms(ctx, repos),
		g:               g,
		provider:        cfg.Provider,
		recorder:        cfg.Recorder,
		writerMaxTokens: cfg.MaxOutputTokens,
		// The writer sees the post block too, so it knows the campaign's
		// voice and the current content without a second read.
		writerSystem:  actx.writerSystem(p.writer),
		writerPrompt:  p.writer,
		contextTmpl:   p.context,
		writerContent: post.Content,
		content:       post.Content,
		original:      post.Content,
	}
	// The writer's copy and the tools' progress stream to the client
	// through the turn.
	st.onEvent = func(kind SSEEventKind, data any) { assistant.Emit(ctx, string(kind), data) }
	block := "<post id=\"" + post.ID + "\">\n" + strings.TrimSpace(actx.ContextBlock)
	if cfg.ScheduleService != nil {
		if sb := buildSchedulingContext(ctx, post, repos); sb != "" {
			block += "\n\n" + strings.TrimSpace(sb)
		}
	}
	if pb := buildPieceContext(ctx, post, repos, st.platforms); pb != "" {
		block += "\n\n" + strings.TrimSpace(pb)
	}
	return withRequestState(ctx, st), block + "\n</post>\n\n", nil
}

// loadPlatforms backs the clonePost tool's platform-name resolution. It is
// best-effort: a failure only disables cross-platform clones.
func loadPlatforms(ctx context.Context, repos PostAssistantRepos) []models.Platform {
	if repos.Platforms == nil {
		return nil
	}
	ps, err := repos.Platforms.List(ctx)
	if err != nil {
		slog.WarnContext(ctx, "load platforms failed, clone name-resolution degraded", logging.AttrComponent, logComponent, logging.AttrError, err)
		return nil
	}
	return ps
}

// end streams the completion of each committed tool result, announces the
// work on the post, and returns the turn's post result.
func end(ctx context.Context) (*assistant.PackResult, error) {
	st := getRequestState(ctx)
	r := st.result()
	if r == nil {
		return nil, nil
	}
	if cr := r.CloneResult; cr != nil {
		assistant.Emit(ctx, string(SSEEventCloneComplete), CloneCompleteEventPayload(*cr))
		assistantkit.Touch(ctx, "post", cr.NewPostID)
	}
	if rr := r.RestoreResult; rr != nil {
		assistant.Emit(ctx, string(SSEEventRestoreComplete), RestoreCompleteEventPayload(*rr))
		assistantkit.Touch(ctx, "post", st.postID)
	}
	if sr := r.ScheduleResult; sr != nil {
		assistant.Emit(ctx, string(SSEEventScheduleComplete), ScheduleCompleteEventPayload(*sr))
		assistantkit.Touch(ctx, "post", st.postID)
	}
	if len(r.NotesCreated) > 0 {
		assistantkit.Touch(ctx, "note", "")
	}
	if p := r.AdaptPlan; p != nil {
		assistant.Emit(ctx, string(SSEEventAdaptPlanComplete), p)
	}
	if a := r.Adaptations; a != nil {
		assistant.Emit(ctx, string(SSEEventAdaptComplete), a)
		for _, p := range a.Posts {
			assistantkit.Touch(ctx, "post", p.PostID)
		}
		assistantkit.Touch(ctx, "post", st.postID)
	}
	if p := r.CarryOverPlan; p != nil {
		assistant.Emit(ctx, string(SSEEventCarryOverPlanDone), p)
	}
	if c := r.CarriedOver; c != nil {
		assistant.Emit(ctx, string(SSEEventCarryOverComplete), c)
		for _, p := range c.Saved {
			assistantkit.Touch(ctx, "post", p.PostID)
		}
		assistantkit.Touch(ctx, "post", st.postID)
	}
	// Only committed work is announced: a read or an offer changed nothing.
	if r.Action != "" {
		publishFinalised(st.hub, st.postID, st.owner, r.Action)
		notifyFinalised(st.notifier, st.tenant, st.owner, st.postID, r)
	}
	return &assistant.PackResult{Value: r, Fallback: r.Explanation}, nil
}

// notifyFinalised leaves the post's owner a notification that the assistant
// finished work on the post: the tab that asked hides its live echo, so it is
// for other devices and a later return. The dedupe key keeps one unread row
// per post however many turns follow. It uses a fresh tenant-scoped context,
// bounded: the request's may be done.
func notifyFinalised(n *notify.Service, tenantID, ownerID, postID string, r *PostAssistantResponse) {
	if n == nil || ownerID == "" || tenantID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(tenantctx.With(context.Background(), tenantID), 5*time.Second)
	defer cancel()
	_ = n.Emit(ctx, ownerID, notify.Spec{
		Level:      models.NotificationLevelSuccess,
		Type:       "assistant.completed",
		Title:      "Assistant finished",
		Body:       "The post assistant finished your request.",
		EntityType: "post",
		EntityID:   postID,
		ActionURL:  "/posts/" + postID,
		Data:       map[string]any{"action": r.Action},
		DedupeKey:  "assistant.completed:" + postID,
	})
}

// result is what the turn's tools committed, labelled by the most telling:
// adaptations or a carry-over over a clone, restore or schedule, those over
// an edit, and an edit over notes; with what a read or an offer found,
// which labels nothing. nil when the turn did neither.
func (st *requestState) result() *PostAssistantResponse {
	r := &PostAssistantResponse{}
	if e := st.editResult; e != nil {
		r.Action, r.UpdatedContent, r.SaveVersion, r.VersionNote = actionEdited, st.content, e.SaveVersion, e.Note
		r.Explanation = "Updated the post."
		if len(e.Problems) > 0 {
			r.Explanation = "Updated the post, but it still needs a hand: " + strings.Join(e.Problems, "; ") + "."
		}
		r.Lines = textdiff.Targeted(st.original, st.content)
	}
	if n := len(st.noteResults); n > 0 {
		for _, note := range st.noteResults {
			r.NotesCreated = append(r.NotesCreated, NotePayload{ID: note.ID, Type: string(note.Type), Title: note.Title, Body: note.Body})
		}
		if r.Action == "" {
			r.Action, r.Explanation = actionNoted, "Saved a note."
			if n > 1 {
				r.Explanation = fmt.Sprintf("Saved %d notes.", n)
			}
		}
	}
	if sr := st.scheduleResult; sr != nil {
		mode := "auto-publish"
		if !sr.AutoPublish {
			mode = "manual publishing"
		}
		r.Action, r.Explanation = actionScheduled, fmt.Sprintf("Scheduled this post for %s (%s).", sr.ScheduledAt.Format("Jan 2, 2006 15:04 MST"), mode)
		r.ScheduleResult = &ScheduleResultPayload{ScheduledAt: sr.ScheduledAt.Format(time.RFC3339), Status: string(sr.Status), AutoPublish: sr.AutoPublish, Promoted: sr.Promoted}
	}
	if rr := st.restoreResult; rr != nil {
		// The content is the post's after the turn's last edit or restore,
		// whichever ran later.
		r.Action, r.UpdatedContent = actionRestored, st.content
		r.Explanation = fmt.Sprintf("Restored the post to version %d (saved as version %d). Your previous content is kept in the history.", rr.RestoredFromVersion, rr.NewVersionNumber)
		if rr.NoOp {
			r.Explanation = fmt.Sprintf("The post already matches version %d — nothing to restore.", rr.RestoredFromVersion)
		}
		r.RestoreResult = &RestoreResultPayload{RestoredFromVersion: rr.RestoredFromVersion, NewVersionNumber: rr.NewVersionNumber, NoOp: rr.NoOp}
	}
	if cr := st.cloneResult; cr != nil {
		r.Action, r.Explanation = actionCloned, fmt.Sprintf("Cloned this post into a new draft (#%s).", cr.Post.ID)
		r.CloneResult = &CloneResultPayload{NewPostID: cr.Post.ID, PlatformID: cr.Post.PlatformID, PostType: cr.ResolvedPostType, Adapted: cr.Adapted}
	}
	st.pieceResult(r)
	if r.Action == "" && r.AdaptPlan == nil && r.CarryOverPlan == nil && r.PieceStats == nil && r.Adaptations == nil && r.CarriedOver == nil {
		return nil
	}
	return r
}

// pieceResult adds to r what the turn's tools did across the post's
// platforms: an adapt or carry-over offer and the figures read, then the
// drafts created and the changes saved, which label the turn.
func (st *requestState) pieceResult(r *PostAssistantResponse) {
	r.PieceStats = st.pieceStatsResult
	if p := st.adaptPlan; p != nil {
		r.AdaptPlan = p
		if r.Action == "" {
			r.Explanation = "Offered " + countOf(len(p.Targets), "draft", "drafts") + " adapted from the original."
		}
	}
	if p := st.carryOverPlan; p != nil {
		r.CarryOverPlan = p
		if r.Action == "" {
			r.Explanation = "Offered the original's change for " + countOf(len(p.Items), "post", "posts") + "."
		}
	}
	if r.Action == "" && r.PieceStats != nil && r.Explanation == "" {
		r.Explanation = "Read how the post did on every platform."
	}
	// A run labels the turn only when it made something: one where every
	// item failed changed nothing.
	if a := st.adaptations; a != nil {
		r.Adaptations, r.Explanation = a, "None of the drafts could be created."
		if len(a.Posts) > 0 {
			r.Action, r.Explanation = actionAdapted, "Created "+countOf(len(a.Posts), "draft", "drafts")+" adapted from the original."
		}
	}
	if c := st.carriedOver; c != nil {
		r.CarriedOver, r.Explanation = c, "None of the adaptations could be saved."
		if len(c.Saved) > 0 {
			r.Action, r.Explanation = actionCarriedOver, "Carried the original's change over to "+countOf(len(c.Saved), "post", "posts")+"."
		}
	}
}

// Action values of PostAssistantResponse.Action.
const (
	actionEdited      = "edited"
	actionCloned      = "cloned"
	actionRestored    = "restored"
	actionScheduled   = "scheduled"
	actionNoted       = "noted"
	actionAdapted     = "adapted"
	actionCarriedOver = "carried_over"
)

// publishFinalised announces committed work on the post on the shared event
// hub, so its other open tabs refresh. Topic is "entity:post:<id>", type
// "assistant.completed".
func publishFinalised(hub eventhub.Hub, postID, ownerID, action string) {
	if hub == nil {
		return
	}
	id, err := models.NewID()
	if err != nil {
		slog.Error("cannot mint event id", logging.AttrComponent, logComponent, logging.AttrError, err)
		return
	}
	ev := eventhub.Event{
		ID:      id,
		Topic:   "entity:post:" + postID,
		UserID:  ownerID,
		Type:    "assistant.completed",
		Payload: map[string]any{"postId": postID, "action": action},
	}
	if err := hub.Publish(context.Background(), ev); err != nil {
		slog.Error("hub publish failed", logging.AttrComponent, logComponent, "post_id", postID, logging.AttrError, err)
	}
}
