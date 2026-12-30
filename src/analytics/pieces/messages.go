package pieces

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"github.com/ogen-app/ogen/src/analytics/performers"
)

// MessageRow is a message on the performers board, ranked on its summed
// interactions and dated by its original.
type MessageRow struct {
	// PieceID is null for a post in no set.
	PieceID *string `json:"piece_id"`
	// PostID is the original's, or the post's.
	PostID     string `json:"post_id"`
	CampaignID string `json:"campaign_id"`
	Title      string `json:"title"`
	// Platforms are the platforms of its members counted.
	Platforms   []string `json:"platforms"`
	Engagements int      `json:"engagements"`
	// Interactions are its members' reactions + comments + shares + link
	// clicks; the board ranks on them.
	Interactions int       `json:"interactions"`
	PublishedAt  time.Time `json:"published_at"`
	// BestPlatformID is the platform of its best member (see Best).
	BestPlatformID *string `json:"best_platform_id"`
	// Account, Reach and ReachStillAccruing are a message of one member's
	// post as the board by post shows it; omitted on a message of more.
	Account            *performers.Account `json:"account,omitzero"`
	Reach              *int                `json:"reach,omitzero"`
	ReachStillAccruing *bool               `json:"reach_still_accruing,omitzero"`
}

// MessagesResult is the board by message.
type MessagesResult struct {
	Best  []MessageRow
	Worst []MessageRow
	// TotalPosts counts the members of the messages ranked; TotalMessages
	// the messages.
	TotalPosts    int
	TotalMessages int
}

// KeepMembers is msg with only the members keep accepts; false when none is
// left.
func KeepMembers(msg Message, keep func(Member) bool) (Message, bool) {
	msg.Members = slices.DeleteFunc(slices.Clone(msg.Members), func(m Member) bool { return !keep(m) })
	return msg, len(msg.Members) > 0
}

// BuildMessages ranks msgs on their summed interactions, then the later date,
// then post id, and splits them into the top and the bottom limit (default
// 5, at most 20), the bottom weakest first, as the board by post does.
func BuildMessages(msgs []Message, limit int) MessagesResult {
	if limit <= 0 {
		limit = performers.DefaultLimit
	}
	limit = min(limit, performers.MaxLimit)
	rows := make([]MessageRow, len(msgs))
	var res MessagesResult
	for i, msg := range msgs {
		res.TotalPosts += len(msg.Members)
		rows[i] = messageRow(msg)
	}
	slices.SortStableFunc(rows, func(a, b MessageRow) int {
		return cmp.Or(cmp.Compare(b.Interactions, a.Interactions), b.PublishedAt.Compare(a.PublishedAt), cmp.Compare(a.PostID, b.PostID))
	})
	res.TotalMessages = len(rows)
	nb := min(limit, len(rows))
	res.Best = slices.Clone(rows[:nb])
	if nw := min(limit, len(rows)-nb); nw > 0 {
		res.Worst = slices.Clone(rows[len(rows)-nw:])
		slices.Reverse(res.Worst)
	}
	if res.Best == nil {
		res.Best = []MessageRow{}
	}
	if res.Worst == nil {
		res.Worst = []MessageRow{}
	}
	return res
}

func messageRow(msg Message) MessageRow {
	members := slices.Clone(msg.Members)
	sortMembers(members)
	t := Sum(members)
	row := MessageRow{PostID: msg.PostID, CampaignID: msg.CampaignID, Title: msg.Title, PublishedAt: msg.Date,
		Engagements: t.Engagements, Interactions: t.Interactions, Platforms: []string{}}
	if msg.PieceID != "" {
		row.PieceID = new(msg.PieceID)
	}
	for _, m := range members {
		if !slices.Contains(row.Platforms, m.PlatformID) {
			row.Platforms = append(row.Platforms, m.PlatformID)
		}
	}
	if best := Best(members); best != nil {
		row.BestPlatformID = new(best.PlatformID)
	}
	if len(members) == 1 && members[0].Metrics != nil {
		m := members[0]
		row.Account, row.Reach, row.ReachStillAccruing = new(m.Account), new(m.Metrics.Reach), new(m.ReachStillAccruing)
	}
	return row
}

// Cell is a message's member on one platform in the grid.
type Cell struct {
	PostID         string   `json:"post_id"`
	AgainstTypical *float64 `json:"against_typical"`
	Direction      *string  `json:"direction" enums:"above,typical,below"`
	Baseline       *string  `json:"baseline" enums:"insufficient_history,no_reach"`
	EngagementRate *float64 `json:"engagement_rate"`
	MetricsState   string   `json:"metrics_state" enums:"ready,awaiting_platform,not_tracked"`
}

// GridRow is a message in the grid: a cell per platform, null where it
// wasn't adapted to it.
type GridRow struct {
	PieceID     *string          `json:"piece_id"`
	PostID      string           `json:"post_id"`
	Title       string           `json:"title"`
	PublishedAt time.Time        `json:"published_at"`
	Cells       map[string]*Cell `json:"cells"`
}

// Grid is a campaign's messages × platforms.
type Grid struct {
	// Platforms are the platforms with a member among the rows, in
	// platformOrder.
	Platforms []string  `json:"platforms"`
	Rows      []GridRow `json:"rows"`
}

// BuildGrid lays msgs out newest first against every platform one of them
// went out on, ordered as platformOrder (platform ids by sort order). Two
// members on one platform give the cell to the one that did better (see
// Best).
func BuildGrid(msgs []Message, platformOrder []string) Grid {
	present := map[string]bool{}
	for _, msg := range msgs {
		for _, m := range msg.Members {
			present[m.PlatformID] = true
		}
	}
	g := Grid{Platforms: []string{}, Rows: make([]GridRow, 0, len(msgs))}
	for _, id := range platformOrder {
		if present[id] {
			g.Platforms = append(g.Platforms, id)
			delete(present, id)
		}
	}
	g.Platforms = append(g.Platforms, slices.Sorted(maps.Keys(present))...)
	msgs = slices.Clone(msgs)
	slices.SortStableFunc(msgs, func(a, b Message) int {
		return cmp.Or(b.Date.Compare(a.Date), cmp.Compare(a.PostID, b.PostID))
	})
	for _, msg := range msgs {
		row := GridRow{PostID: msg.PostID, Title: msg.Title, PublishedAt: msg.Date, Cells: make(map[string]*Cell, len(g.Platforms))}
		if msg.PieceID != "" {
			row.PieceID = new(msg.PieceID)
		}
		for _, platform := range g.Platforms {
			row.Cells[platform] = cellOf(msg.Members, platform)
		}
		g.Rows = append(g.Rows, row)
	}
	return g
}

// cellOf is the member on platform; nil when none.
func cellOf(members []Member, platform string) *Cell {
	var on []Member
	for _, m := range members {
		if m.PlatformID == platform {
			on = append(on, m)
		}
	}
	if len(on) == 0 {
		return nil
	}
	pick := &on[0]
	if best := Best(on); best != nil {
		pick = best
	}
	r := Row(*pick)
	return &Cell{PostID: pick.PostID, AgainstTypical: r.AgainstTypical, Direction: r.Direction, Baseline: r.Baseline,
		EngagementRate: r.EngagementRate, MetricsState: r.MetricsState}
}
