package assistant

import (
	"context"
	"errors"

	"github.com/ogen-app/ogen/src/domain/viewcontext"
	"github.com/ogen-app/ogen/src/genkit/flows/internal/assistantkit"
	"github.com/ogen-app/ogen/src/usecase/viewresolve"
)

// What a pack's tools read from the turn they run in. Outside a turn — an
// offer confirmed from its card — Scope is the offer's thread and Emit does
// nothing.

// NewTurnContext is a turn of a thread for running pack tools outside the
// orchestrator — a test, or a job acting for a thread. It collects touches
// like a turn does; onEvent may be nil.
func NewTurnContext(ctx context.Context, scope viewcontext.Scope, onEvent OnEventFunc) (context.Context, func() []assistantkit.Touched) {
	return NewViewTurnContext(ctx, viewcontext.ViewContext{Version: viewcontext.Version, Screen: "home", Scope: scope}, onEvent)
}

// NewViewTurnContext is NewTurnContext with the user's screen as view.
func NewViewTurnContext(ctx context.Context, view viewcontext.ViewContext, onEvent OnEventFunc) (context.Context, func() []assistantkit.Touched) {
	r := &viewresolve.Resolved{View: &view}
	if f := view.Focus; f != nil {
		r.Focus = &viewresolve.Item{Kind: f.Kind, ID: f.ID}
	}
	st := newTurnState(r, nil)
	st.emit = onEvent
	return withTurnState(ctx, st), st.touches.List
}

// Scope is the thread the running tool works in.
func Scope(ctx context.Context) (viewcontext.Scope, bool) {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return viewcontext.Scope{}, false
	}
	return st.view.View.Scope, true
}

// Window is the analytics window the turn reads: the one set in the turn,
// else the one on the user's screen; nil when none.
func Window(ctx context.Context) *viewcontext.Window {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return nil
	}
	return st.currentWindow()
}

// ErrNoAnalyticsScreen is SetWindow when the screen isn't an analytics one.
var ErrNoAnalyticsScreen = errors.New("the window applies on the analytics screens; navigate to one first")

// SetWindow asks the client to show the analytics screen on view — the
// user's, or the one the turn navigated to — over the window merge makes
// from the current one (nil when none), and reads it for the rest of the
// turn. The merge runs under the turn's planning lock, so tool calls made
// together each build on the other's window. It returns the screen and the
// window set; an error from merge leaves the window as it was.
//
// A campaign's Analytics tab is narrowed to its campaign by its address,
// so merge sees that campaign even when the tab's window doesn't name it,
// and a window over another campaign lands on that campaign's tab, one over
// the whole workspace on the workspace's dashboard.
func SetWindow(ctx context.Context, merge func(cur *viewcontext.Window) (viewcontext.Window, error)) (viewcontext.Screen, viewcontext.Window, error) {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return "", viewcontext.Window{}, err
	}
	st.planning.Lock()
	defer st.planning.Unlock()
	screen, campaign := st.currentScreen(), st.currentCampaign()
	if !screen.Analytics() {
		return "", viewcontext.Window{}, ErrNoAnalyticsScreen
	}
	cur := st.currentWindow()
	if screen.InCampaign() && (cur == nil || cur.CampaignID == "") {
		var tab viewcontext.Window
		if cur != nil {
			tab = cur.Clone()
		}
		tab.CampaignID = campaign
		cur = &tab
	}
	w, err := merge(cur)
	if err != nil {
		return "", viewcontext.Window{}, err
	}
	if screen.InCampaign() && w.CampaignID != campaign {
		if w.CampaignID == "" {
			screen = "analytics"
		}
		campaign = w.CampaignID
	}
	var before *viewcontext.Window
	if cur != nil {
		before = new(cur.Clone())
	}
	st.addUI(UIAction{Type: UISetWindow, Screen: screen, CampaignID: campaign, Window: &w, Before: before, Changed: w.Changes(cur)})
	return screen, w, nil
}

// AnalyticsView is Window together with the campaign the analytics screen
// the turn is on is narrowed to by its address — a campaign's Analytics
// tab's, none on the workspace's dashboard — and whether the turn is on one,
// all read at once, so a set_window made alongside can't put the window of
// one screen with the campaign of another. Off the dashboards the campaign
// is empty.
func AnalyticsView(ctx context.Context) (w *viewcontext.Window, campaign string, onDashboard bool) {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return nil, "", false
	}
	w, campaign, onDashboard = st.analyticsView()
	if !onDashboard {
		campaign = ""
	}
	return w, campaign, onDashboard
}

// OpenConnect asks the client to open the settings screen's connect flow
// for c: the caller has checked its platform and account. It never runs
// the flow.
func OpenConnect(ctx context.Context, c UIConnect) error {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return err
	}
	st.planning.Lock()
	defer st.planning.Unlock()
	st.addUI(UIAction{Type: UIOpenConnect, Screen: "settings", Connect: &c})
	return nil
}

// OpenAddSource asks the client to open the campaign's Assets tab ready to
// upload a document or import a link, by via when it names one. The user
// adds the source. Opened from an offer's option, waiting is the request
// that offer leaves waiting for the source; opened otherwise, nothing waits
// and waiting is dropped.
func OpenAddSource(ctx context.Context, campaignID string, via AddSourceVia, waiting *UIWaiting) error {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return err
	}
	st.planning.Lock()
	defer st.planning.Unlock()
	a := UIAction{Type: UIOpenAddSource, Screen: "campaign.assets", CampaignID: campaignID, Via: via}
	if id := assistantkit.OfferID(ctx); id != "" && waiting != nil {
		w := *waiting
		w.ProposalID = id
		a.Waiting = &w
	}
	st.addUI(a)
	return nil
}

// CalendarOnScreen is the calendar the user is on while the turn is still
// on it, with the days it shows and the filter it draws under; nil off a
// calendar, once the turn moved elsewhere, or with no days sent.
func CalendarOnScreen(ctx context.Context) *viewcontext.ViewContext {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return nil
	}
	return st.calendarOnScreen()
}

// Selected is the ids of the items of kind selected on the user's screen,
// as many as the client sent; nil when the selection is of another kind.
func Selected(ctx context.Context, kind viewcontext.EntityKind) []string {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return nil
	}
	if sel := st.view.View.Selection; sel != nil && sel.Kind == kind {
		return sel.IDs
	}
	return nil
}

// FocusedAsset is the asset the user's screen shows, on an asset page; ""
// on any other screen. It is the screen the message was sent from, not one a
// navigate in the turn moves to.
func FocusedAsset(ctx context.Context) string {
	return Focused(ctx, viewcontext.KindAsset)
}

// Focused is the id of the item of kind the turn's screen shows, if it
// shows one.
func Focused(ctx context.Context, kind viewcontext.EntityKind) string {
	st, err := turnStateFrom(ctx)
	if err != nil {
		return ""
	}
	if f := st.view.Focus; f != nil && f.Kind == kind {
		return f.ID
	}
	return ""
}

// CampaignID is the thread's campaign; empty outside a campaign thread.
func CampaignID(ctx context.Context) string {
	if s, ok := Scope(ctx); ok && s.Kind == "campaign" {
		return s.ID
	}
	return ""
}

// Emit streams a pack's own event to the client, e.g. a sub-flow's progress.
// The kinds the core streams itself are dropped.
func Emit(ctx context.Context, kind string, data any) {
	st, err := turnStateFrom(ctx)
	if err != nil || st.emit == nil {
		return
	}
	switch SSEEventKind(kind) {
	case SSEEventExplanationDelta, SSEEventToolCall, SSEEventToolResult, SSEEventComplete, SSEEventError,
		SSEEventPackLoaded, SSEEventUIAction:
		return
	}
	st.emit(SSEEventKind(kind), data)
}
