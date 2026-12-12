package repository

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

var (
	// ErrFeedbackMergeIntoSelf is a merge of an item into itself or into an
	// item merged into it.
	ErrFeedbackMergeIntoSelf = errors.New("an item can't be merged into itself or its own duplicate")
	// ErrFeedbackNotAuthor is an edit of another admin's message.
	ErrFeedbackNotAuthor = errors.New("only the message's author can edit it")
	// ErrFeedbackEditWindow is an edit after the edit window closed.
	ErrFeedbackEditWindow = errors.New("the message can no longer be edited")
)

// Feedback event kinds besides FeedbackEventStatus.
const (
	FeedbackEventAssigned      = "assigned"
	FeedbackEventTagged        = "tagged"
	FeedbackEventIssueLinked   = "issue_linked"
	FeedbackEventIssueUnlinked = "issue_unlinked"
	FeedbackEventMessageEdited = "message_edited"
)

// Skip reasons of a bulk write.
const (
	FeedbackSkipNotFound       = "not_found"
	FeedbackSkipManualOverride = "skipped_manual_override"
)

// FeedbackActor is who made a write. Email is empty for the system.
type FeedbackActor struct {
	Kind  string // admin | linear | system
	Email string
	Name  string
}

// Actor kinds.
const (
	FeedbackActorAdmin  = "admin"
	FeedbackActorLinear = "linear"
	FeedbackActorSystem = "system"
)

// FeedbackReply is a public reply stored with a write.
type FeedbackReply struct {
	Body        string
	AuthorLabel string
}

// FeedbackStatusChange moves items to To.
type FeedbackStatusChange struct {
	To     models.FeedbackStatus
	Reason string
	// RootID is the item a duplicate is merged into; set for To duplicate.
	RootID string
	// Reply, when set, is stored on each moved item in the same write.
	Reply *FeedbackReply
	Actor FeedbackActor
	// Notifying marks a change the tester is told about: it bumps the item's
	// activity_at and that of the items merged into it, so they show unread.
	Notifying bool
}

// FeedbackChange is what a write did to one item. Skipped is a skip reason;
// Unchanged is an item already in the status (no event, nothing to tell).
type FeedbackChange struct {
	ID        string
	From      models.FeedbackStatus
	Skipped   string
	Unchanged bool
	// Message is the reply stored with the change, if any.
	Message *models.FeedbackMessage
}

// FeedbackNewMessage is a reply or note to add.
type FeedbackNewMessage struct {
	FeedbackID  string
	Body        string
	Internal    bool
	AuthorLabel string
	Actor       FeedbackActor
	// Notifying: a reply the tester is told about bumps activity_at.
	Notifying bool
}

// FeedbackTx is a write's transaction as its deliver step sees it: reads of
// the items as the transaction sees them, and the transaction itself for the
// rows and jobs delivery writes.
type FeedbackTx interface {
	// ByIDs loads items by id, oldest first.
	ByIDs(ctx context.Context, ids []string) ([]FeedbackAdminRow, error)
	// Followers lists the items merged into any of rootIDs.
	Followers(ctx context.Context, rootIDs []string) ([]FeedbackAdminRow, error)
	// DB runs queries in the transaction.
	DB() bun.IDB
	// SQL is the transaction for writers that take a *sql.Tx.
	SQL() *sql.Tx
}

type feedbackTx struct {
	tx bun.Tx
}

func (t feedbackTx) DB() bun.IDB  { return t.tx }
func (t feedbackTx) SQL() *sql.Tx { return t.tx.Tx }

func (t feedbackTx) ByIDs(ctx context.Context, ids []string) ([]FeedbackAdminRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []FeedbackAdminRow
	if err := rowsQuery(t.tx, &rows).Where("fb.id IN (?)", bun.List(ids)).OrderExpr("fb.created_at, fb.id").Scan(ctx); err != nil {
		return nil, err
	}
	return rows, hydrate(ctx, t.tx, rows)
}

func (t feedbackTx) Followers(ctx context.Context, rootIDs []string) ([]FeedbackAdminRow, error) {
	if len(rootIDs) == 0 {
		return nil, nil
	}
	var rows []FeedbackAdminRow
	err := rowsQuery(t.tx, &rows).Where("fb.merged_into_id IN (?)", bun.List(rootIDs)).OrderExpr("fb.created_at, fb.id").Scan(ctx)
	return rows, err
}

// FeedbackDeliver runs as a write's last step, before it commits: it reads
// what changed through tx and writes what the testers are told. An error rolls
// the whole write back, so a change is never stored without its delivery.
type FeedbackDeliver func(ctx context.Context, tx FeedbackTx, changes []FeedbackChange) error

func runDeliver(ctx context.Context, tx bun.Tx, deliver FeedbackDeliver, changes []FeedbackChange) error {
	if deliver == nil {
		return nil
	}
	return deliver(ctx, feedbackTx{tx}, changes)
}

// lockedFeedback is the part of an item a write reads under its row lock.
type lockedFeedback struct {
	ID                  string                `bun:"id"`
	TenantID            string                `bun:"tenant_id"`
	Status              models.FeedbackStatus `bun:"status"`
	StatusChangedByKind string                `bun:"status_changed_by_kind"`
	MergedIntoID        *string               `bun:"merged_into_id"`
}

// lock reads ids under FOR UPDATE, by id.
func lock(ctx context.Context, tx bun.Tx, ids []string) (map[string]lockedFeedback, error) {
	var rows []lockedFeedback
	if err := tx.NewSelect().Model((*models.Feedback)(nil)).
		Column("id", "tenant_id", "status", "status_changed_by_kind", "merged_into_id").
		Where("fb.id IN (?)", bun.List(ids)).
		OrderExpr("fb.id").
		For("UPDATE").
		Scan(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]lockedFeedback, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out, nil
}

// overridden reports whether a Linear-driven change must leave row alone: an
// admin set its status last.
func overridden(a FeedbackActor, row lockedFeedback) bool {
	return a.Kind == FeedbackActorLinear && row.StatusChangedByKind == FeedbackActorAdmin
}

// closedStatus reports whether s closes an item.
func closedStatus(s models.FeedbackStatus) bool {
	return s == models.FeedbackStatusDone || s == models.FeedbackStatusRejected || s == models.FeedbackStatusDuplicate
}

func (r *feedbackAdminRepository) SetStatus(ctx context.Context, ids []string, ch FeedbackStatusChange, deliver FeedbackDeliver) ([]FeedbackChange, error) {
	ctx = adminCtx(ctx)
	var out []FeedbackChange
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if out, err = applyStatus(ctx, tx, ids, ch); err != nil {
			return err
		}
		return runDeliver(ctx, tx, deliver, out)
	})
	return out, err
}

// applyStatus moves ids to ch.To inside tx. A Linear-driven move is skipped
// for an item whose status an admin set last.
func applyStatus(ctx context.Context, tx bun.Tx, ids []string, ch FeedbackStatusChange) ([]FeedbackChange, error) {
	locked, err := lock(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]FeedbackChange, 0, len(ids))
	for _, id := range ids {
		row, ok := locked[id]
		switch {
		case !ok:
			out = append(out, FeedbackChange{ID: id, Skipped: FeedbackSkipNotFound})
			continue
		case overridden(ch.Actor, row):
			out = append(out, FeedbackChange{ID: id, From: row.Status, Skipped: FeedbackSkipManualOverride})
			continue
		}
		c := FeedbackChange{ID: id, From: row.Status}
		same := row.Status == ch.To && (ch.To != models.FeedbackStatusDuplicate || deref(row.MergedIntoID) == ch.RootID)
		if same {
			c.Unchanged = true
		} else if err := moveStatus(ctx, tx, row, ch); err != nil {
			return nil, err
		}
		if ch.Reply != nil {
			m, err := insertMessage(ctx, tx, row.TenantID, FeedbackNewMessage{
				FeedbackID: id, Body: ch.Reply.Body, AuthorLabel: ch.Reply.AuthorLabel, Actor: ch.Actor, Notifying: ch.Notifying,
			})
			if err != nil {
				return nil, err
			}
			c.Message = m
		}
		out = append(out, c)
	}
	return out, nil
}

// moveStatus writes one item's status change and its event.
func moveStatus(ctx context.Context, tx bun.Tx, row lockedFeedback, ch FeedbackStatusChange) error {
	var root any
	if ch.To == models.FeedbackStatusDuplicate {
		root = ch.RootID
	}
	q := tx.NewUpdate().Model((*models.Feedback)(nil)).
		Set("status = ?", ch.To).
		Set("status_changed_by_kind = ?", ch.Actor.Kind).
		Set("status_changed_at = now()").
		Set("updated_at = now()").
		Set("merged_into_id = ?", root).
		Where("fb.id = ?", row.ID)
	if closedStatus(ch.To) {
		q = q.Set("closed_at = COALESCE(fb.closed_at, now())")
	} else {
		q = q.Set("closed_at = NULL")
	}
	if ch.Notifying {
		q = q.Set("activity_at = now()")
	}
	if _, err := q.Exec(ctx); err != nil {
		return err
	}
	if ch.Notifying && ch.To != models.FeedbackStatusDuplicate {
		// The testers of items merged into this one see its timeline.
		if _, err := tx.NewUpdate().Model((*models.Feedback)(nil)).
			Set("activity_at = now()").
			Where("fb.merged_into_id = ?", row.ID).
			Exec(ctx); err != nil {
			return err
		}
	}
	payload := models.JSONMap{}
	if ch.To == models.FeedbackStatusDuplicate {
		payload["original_id"] = ch.RootID
	}
	return insertEvent(ctx, tx, row.TenantID, row.ID, models.FeedbackEventStatus, ch.Actor, payload, func(e *models.FeedbackEvent) {
		e.FromStatus, e.ToStatus, e.Reason = row.Status, ch.To, ch.Reason
	})
}

func insertEvent(ctx context.Context, tx bun.IDB, tenantID, feedbackID, kind string, a FeedbackActor, payload models.JSONMap, fill func(*models.FeedbackEvent)) error {
	id, err := models.NewID()
	if err != nil {
		return err
	}
	if payload == nil {
		payload = models.JSONMap{}
	}
	e := &models.FeedbackEvent{
		ID: id, FeedbackID: feedbackID, Kind: kind,
		Actor: a.Email, ActorKind: a.Kind, ActorName: a.Name, Payload: payload,
	}
	e.TenantID = tenantID
	if fill != nil {
		fill(e)
	}
	_, err = tx.NewInsert().Model(e).ExcludeColumn("created_at").Returning("created_at").Exec(ctx)
	return err
}

// insertMessage stores a reply or note; a reply sets the item's first reply
// time and, when notifying, bumps its activity.
func insertMessage(ctx context.Context, tx bun.IDB, tenantID string, nm FeedbackNewMessage) (*models.FeedbackMessage, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	m := &models.FeedbackMessage{
		ID: id, FeedbackID: nm.FeedbackID, Body: nm.Body, Internal: nm.Internal, Silent: !nm.Internal && !nm.Notifying,
		Author: nm.Actor.Email, AuthorName: nm.Actor.Name, AuthorLabel: nm.AuthorLabel,
	}
	m.TenantID = tenantID
	if _, err := tx.NewInsert().Model(m).ExcludeColumn("created_at").Returning("created_at").Exec(ctx); err != nil {
		return nil, err
	}
	if nm.Internal {
		return m, nil
	}
	q := tx.NewUpdate().Model((*models.Feedback)(nil)).
		Set("first_reply_at = COALESCE(fb.first_reply_at, now())").
		Set("updated_at = now()").
		Where("fb.id = ?", nm.FeedbackID)
	if nm.Notifying {
		q = q.Set("activity_at = now()")
	}
	if _, err = q.Exec(ctx); err != nil || !nm.Notifying {
		return m, err
	}
	// The testers of items merged into this one read its replies too.
	_, err = tx.NewUpdate().Model((*models.Feedback)(nil)).
		Set("activity_at = now()").
		Where("fb.merged_into_id = ?", nm.FeedbackID).
		Exec(ctx)
	return m, err
}

func (r *feedbackAdminRepository) MarkDuplicate(ctx context.Context, ids []string, originalID string, a FeedbackActor, notifying bool, deliver FeedbackDeliver) (string, []FeedbackChange, error) {
	ctx = adminCtx(ctx)
	var root string
	var out []FeedbackChange
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The original and every item being merged are locked before any is
		// read or moved, so a concurrent merge waits and then sees this one.
		locked, err := lock(ctx, tx, append(slices.Clone(ids), originalID))
		if err != nil {
			return err
		}
		o, ok := locked[originalID]
		if !ok {
			return sql.ErrNoRows
		}
		// Chains are flattened on write, so the root is one hop away.
		root = o.ID
		if o.MergedIntoID != nil {
			root = *o.MergedIntoID
		}
		if slices.Contains(ids, root) {
			return ErrFeedbackMergeIntoSelf
		}
		// Items already merged into the ones that do merge follow the root;
		// a skipped item keeps its duplicates.
		var moving []string
		for _, id := range ids {
			if row, ok := locked[id]; ok && !overridden(a, row) {
				moving = append(moving, id)
			}
		}
		if len(moving) > 0 {
			if _, err := tx.NewUpdate().Model((*models.Feedback)(nil)).
				Set("merged_into_id = ?", root).
				Set("updated_at = now()").
				Where("fb.merged_into_id IN (?)", bun.List(moving)).
				Exec(ctx); err != nil {
				return err
			}
		}
		out, err = applyStatus(ctx, tx, ids, FeedbackStatusChange{
			To: models.FeedbackStatusDuplicate, RootID: root, Actor: a, Notifying: notifying,
		})
		if err != nil {
			return err
		}
		return runDeliver(ctx, tx, deliver, out)
	})
	return root, out, err
}

func (r *feedbackAdminRepository) Assign(ctx context.Context, ids []string, email string, a FeedbackActor) ([]FeedbackChange, error) {
	ctx = adminCtx(ctx)
	var out []FeedbackChange
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := lock(ctx, tx, ids)
		if err != nil {
			return err
		}
		var assignee any
		if email != "" {
			assignee = email
		}
		for _, id := range ids {
			row, ok := locked[id]
			if !ok {
				out = append(out, FeedbackChange{ID: id, Skipped: FeedbackSkipNotFound})
				continue
			}
			if _, err := tx.NewUpdate().Model((*models.Feedback)(nil)).
				Set("assignee_email = ?", assignee).
				Set("updated_at = now()").
				Where("fb.id = ?", id).
				Exec(ctx); err != nil {
				return err
			}
			if err := insertEvent(ctx, tx, row.TenantID, id, FeedbackEventAssigned, a, models.JSONMap{"assignee_email": email}, nil); err != nil {
				return err
			}
			out = append(out, FeedbackChange{ID: id, From: row.Status})
		}
		return nil
	})
	return out, err
}

func (r *feedbackAdminRepository) SetTags(ctx context.Context, id string, tags []string, a FeedbackActor) error {
	ctx = adminCtx(ctx)
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := lock(ctx, tx, []string{id})
		if err != nil {
			return err
		}
		row, ok := locked[id]
		if !ok {
			return sql.ErrNoRows
		}
		if _, err := tx.NewDelete().Model((*models.FeedbackTag)(nil)).Where("fbt.feedback_id = ?", id).Exec(ctx); err != nil {
			return err
		}
		if len(tags) > 0 {
			rows := make([]models.FeedbackTag, len(tags))
			for i, t := range tags {
				rows[i] = models.FeedbackTag{FeedbackID: id, Tag: t}
				rows[i].TenantID = row.TenantID
			}
			if _, err := tx.NewInsert().Model(&rows).Exec(ctx); err != nil {
				return err
			}
		}
		if _, err := tx.NewUpdate().Model((*models.Feedback)(nil)).Set("updated_at = now()").Where("fb.id = ?", id).Exec(ctx); err != nil {
			return err
		}
		return insertEvent(ctx, tx, row.TenantID, id, FeedbackEventTagged, a, models.JSONMap{"tags": tags}, nil)
	})
}

func (r *feedbackAdminRepository) AddMessage(ctx context.Context, nm FeedbackNewMessage, next *FeedbackStatusChange, deliver FeedbackDeliver) (*models.FeedbackMessage, *FeedbackChange, error) {
	ctx = adminCtx(ctx)
	var msg *models.FeedbackMessage
	var change *FeedbackChange
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := lock(ctx, tx, []string{nm.FeedbackID})
		if err != nil {
			return err
		}
		row, ok := locked[nm.FeedbackID]
		if !ok {
			return sql.ErrNoRows
		}
		if msg, err = insertMessage(ctx, tx, row.TenantID, nm); err != nil {
			return err
		}
		changes := []FeedbackChange{{ID: nm.FeedbackID, From: row.Status, Unchanged: true}}
		if next != nil {
			if changes, err = applyStatus(ctx, tx, []string{nm.FeedbackID}, *next); err != nil {
				return err
			}
			change = &changes[0]
		}
		changes[0].Message = msg
		return runDeliver(ctx, tx, deliver, changes)
	})
	return msg, change, err
}

func (r *feedbackAdminRepository) EditMessage(ctx context.Context, id, body string, a FeedbackActor, window time.Duration) (*models.FeedbackMessage, error) {
	ctx = adminCtx(ctx)
	m := new(models.FeedbackMessage)
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := tx.NewSelect().Model(m).Where("fbm.id = ?", id).For("UPDATE").Scan(ctx); err != nil {
			return err
		}
		if !strings.EqualFold(m.Author, a.Email) {
			return ErrFeedbackNotAuthor
		}
		if time.Since(m.CreatedAt) > window {
			return ErrFeedbackEditWindow
		}
		if err := tx.NewUpdate().Model(m).
			Set("body = ?", body).
			Set("edited_at = now()").
			Where("fbm.id = ?", id).
			Returning("body, edited_at").
			Scan(ctx); err != nil {
			return err
		}
		return insertEvent(ctx, tx, m.TenantID, m.FeedbackID, FeedbackEventMessageEdited, a, models.JSONMap{"message_id": id}, nil)
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

// FeedbackLinkMode says how SetIssueLinks treats an item's existing links.
type FeedbackLinkMode string

const (
	FeedbackLinksReplace FeedbackLinkMode = "replace"
	FeedbackLinksAdd     FeedbackLinkMode = "add"
	FeedbackLinksRemove  FeedbackLinkMode = "remove"
)

// Valid reports whether m is a known mode.
func (m FeedbackLinkMode) Valid() bool {
	return m == FeedbackLinksReplace || m == FeedbackLinksAdd || m == FeedbackLinksRemove
}

func (r *feedbackAdminRepository) SetIssueLinks(ctx context.Context, ids []string, links []models.FeedbackIssueLink, mode FeedbackLinkMode, a FeedbackActor) ([]FeedbackChange, error) {
	ctx = adminCtx(ctx)
	var out []FeedbackChange
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		locked, err := lock(ctx, tx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			row, ok := locked[id]
			if !ok {
				out = append(out, FeedbackChange{ID: id, Skipped: FeedbackSkipNotFound})
				continue
			}
			if err := setLinks(ctx, tx, row, links, mode, a); err != nil {
				return err
			}
			out = append(out, FeedbackChange{ID: id, From: row.Status})
		}
		return nil
	})
	return out, err
}

// setLinks applies links to one item, recording each link and unlink.
func setLinks(ctx context.Context, tx bun.Tx, row lockedFeedback, links []models.FeedbackIssueLink, mode FeedbackLinkMode, a FeedbackActor) error {
	var existing []models.FeedbackIssueLink
	if err := tx.NewSelect().Model(&existing).Where("fbl.feedback_id = ?", row.ID).Scan(ctx); err != nil {
		return err
	}
	for _, l := range linksToUnlink(existing, links, mode) {
		if _, err := tx.NewDelete().Model((*models.FeedbackIssueLink)(nil)).
			Where("fbl.feedback_id = ? AND fbl.issue_id = ?", row.ID, l.IssueID).Exec(ctx); err != nil {
			return err
		}
		if err := insertEvent(ctx, tx, row.TenantID, row.ID, FeedbackEventIssueUnlinked, a, models.JSONMap{"key": l.Key, "issue_id": l.IssueID}, nil); err != nil {
			return err
		}
	}
	if mode != FeedbackLinksRemove {
		if err := upsertLinks(ctx, tx, row, existing, links, a); err != nil {
			return err
		}
	}
	_, err := tx.NewUpdate().Model((*models.Feedback)(nil)).Set("updated_at = now()").Where("fb.id = ?", row.ID).Exec(ctx)
	return err
}

// linksToUnlink are the existing links mode drops: the given ones to remove,
// or, replacing, the ones not given.
func linksToUnlink(existing, links []models.FeedbackIssueLink, mode FeedbackLinkMode) []models.FeedbackIssueLink {
	if mode == FeedbackLinksAdd {
		return nil
	}
	given := map[string]bool{}
	for _, l := range links {
		given[l.IssueID] = true
	}
	var out []models.FeedbackIssueLink
	for _, l := range existing {
		if given[l.IssueID] == (mode == FeedbackLinksRemove) {
			out = append(out, l)
		}
	}
	return out
}

// upsertLinks stores links as Harbor last saw them, recording each new one.
func upsertLinks(ctx context.Context, tx bun.Tx, row lockedFeedback, existing, links []models.FeedbackIssueLink, a FeedbackActor) error {
	have := map[string]bool{}
	for _, l := range existing {
		have[l.IssueID] = true
	}
	for _, l := range links {
		l.FeedbackID = row.ID
		l.TenantID = row.TenantID
		if l.Provider == "" {
			l.Provider = "linear"
		}
		if l.SyncedAt.IsZero() {
			l.SyncedAt = time.Now().UTC()
		}
		if _, err := tx.NewInsert().Model(&l).
			On("CONFLICT (feedback_id, issue_id) DO UPDATE").
			Set("key = EXCLUDED.key, url = EXCLUDED.url, title = EXCLUDED.title").
			Set("state_type = EXCLUDED.state_type, state_name = EXCLUDED.state_name, synced_at = EXCLUDED.synced_at").
			Exec(ctx); err != nil {
			return err
		}
		if !have[l.IssueID] {
			if err := insertEvent(ctx, tx, row.TenantID, row.ID, FeedbackEventIssueLinked, a, models.JSONMap{"key": l.Key, "issue_id": l.IssueID}, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *feedbackAdminRepository) ByIDs(ctx context.Context, ids []string) ([]FeedbackAdminRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ctx = adminCtx(ctx)
	var rows []FeedbackAdminRow
	if err := rowsQuery(r.db, &rows).Where("fb.id IN (?)", bun.List(ids)).OrderExpr("fb.created_at, fb.id").Scan(ctx); err != nil {
		return nil, err
	}
	return rows, hydrate(ctx, r.db, rows)
}

func (r *feedbackAdminRepository) Followers(ctx context.Context, rootIDs []string) ([]FeedbackAdminRow, error) {
	if len(rootIDs) == 0 {
		return nil, nil
	}
	ctx = adminCtx(ctx)
	var rows []FeedbackAdminRow
	err := rowsQuery(r.db, &rows).Where("fb.merged_into_id IN (?)", bun.List(rootIDs)).OrderExpr("fb.created_at, fb.id").Scan(ctx)
	return rows, err
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
