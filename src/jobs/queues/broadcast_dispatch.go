package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// A broadcast is sent by broadcast_dispatch, one page of its audience at a
// time. Scheduling queues the first page for the broadcast's time; each page
// counts the audience again (segment rules, list members, topic on, not
// suppressed, confirmed) from the contact after the last one sent, and
// answers with a send_email child per contact plus the next page while any
// are left. Every child's idempotency key is broadcast:<id>:<contact>, so a
// page that runs again sends nobody twice.
const BroadcastDispatchKind = "broadcast_dispatch"

// broadcastPageSize is how many emails one dispatch page queues.
const broadcastPageSize = 500

// BroadcastDispatchTask is one page of a broadcast's send. RunID is the
// outbox row that queued the first page: a page whose run isn't the
// broadcast's current one does nothing, so a cancelled schedule's page that
// still runs sends nothing.
type BroadcastDispatchTask struct {
	BroadcastID string `json:"broadcast_id"`
	Cursor      string `json:"cursor,omitempty"`
	RunID       string `json:"run_id"`
}

// Kind implements JobArgs.
func (BroadcastDispatchTask) Kind() string { return BroadcastDispatchKind }

// BroadcastReader loads a broadcast; sql.ErrNoRows when it is gone.
type BroadcastReader interface {
	Get(ctx context.Context, id string) (*models.EmailBroadcast, error)
}

// BroadcastProgress moves a broadcast through sending. Both are no-ops
// unless runID is the broadcast's current run.
type BroadcastProgress interface {
	BroadcastReader
	// StartSending turns a scheduled broadcast to sending.
	StartSending(ctx context.Context, id, runID string, at time.Time) error
	// FinishSending turns a sending broadcast to sent.
	FinishSending(ctx context.Context, id, runID string, at time.Time) error
}

// BroadcastRecipients pages the contacts a broadcast reaches now.
type BroadcastRecipients interface {
	// ReachableIDs returns, in id order after after, up to limit contacts of
	// the audience who are confirmed, not suppressed and have topic on.
	ReachableIDs(ctx context.Context, audienceID, topic, after string, limit int) ([]string, error)
}

// BroadcastDeps wires broadcast_dispatch. A nil Store disables it.
type BroadcastDeps struct {
	Store     BroadcastProgress
	Audiences BroadcastRecipients
	Now       func() time.Time
}

// BroadcastDispatchProcessor runs broadcast_dispatch pages.
type BroadcastDispatchProcessor struct {
	Deps BroadcastDeps
}

func (s *JobSteps) registerBroadcasts() {
	s.kinds[BroadcastDispatchKind] = (&BroadcastDispatchProcessor{Deps: s.deps.Broadcasts}).step
}

// step sends one page. It makes no outside call, so it runs in one step and
// hands river-service the page's emails and the next page as children.
func (p *BroadcastDispatchProcessor) step(ctx context.Context, in StepInput) (StepOutput, error) {
	var t BroadcastDispatchTask
	if err := json.Unmarshal(in.Args, &t); err != nil || t.BroadcastID == "" {
		return done("skipped_bad_args")
	}
	if p.Deps.Store == nil || p.Deps.Audiences == nil {
		return done("skipped_not_wired")
	}
	children, outcome, err := p.page(ctx, t)
	if err != nil {
		return retry(BroadcastDispatchKind, err)
	}
	return done(outcome, children...)
}

// page decides one page: its outcome and the child jobs to queue. An error
// is transient.
func (p *BroadcastDispatchProcessor) page(ctx context.Context, t BroadcastDispatchTask) ([]ChildJob, string, error) {
	d := p.Deps
	b, err := d.Store.Get(ctx, t.BroadcastID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "skipped_gone", nil
	}
	if err != nil {
		return nil, "", err
	}
	if b.OutboxID != t.RunID {
		return nil, "skipped_superseded", nil
	}
	now := clock(d.Now)
	switch b.Status {
	case models.BroadcastScheduled:
		if err := d.Store.StartSending(ctx, b.ID, t.RunID, now); err != nil {
			return nil, "", err
		}
	case models.BroadcastSending, models.BroadcastSent:
		// A page of a send under way, or the last page running again
		// because its children weren't queued: the keys stop a repeat.
	default:
		return nil, "skipped_" + string(b.Status), nil
	}
	ids, err := d.Audiences.ReachableIDs(ctx, b.AudienceID, b.Topic, t.Cursor, broadcastPageSize)
	if err != nil {
		return nil, "", err
	}
	children := make([]ChildJob, 0, len(ids)+1)
	for _, id := range ids {
		c, err := childJob(broadcastEmail(b, id))
		if err != nil {
			return nil, "", err
		}
		children = append(children, c)
	}
	if len(ids) == broadcastPageSize {
		next, err := childJob(BroadcastDispatchTask{BroadcastID: b.ID, Cursor: ids[len(ids)-1], RunID: t.RunID})
		if err != nil {
			return nil, "", err
		}
		return append(children, next), "dispatched_page", nil
	}
	if err := d.Store.FinishSending(ctx, b.ID, t.RunID, now); err != nil {
		return nil, "", err
	}
	slog.InfoContext(ctx, "broadcast dispatched", logging.AttrComponent, "jobs.broadcast_dispatch", "broadcast_id", b.ID)
	return children, "dispatched_last_page", nil
}

// broadcastEmail is one contact's copy of a broadcast. The worker loads the
// contact and the broadcast when it sends, so both are current.
func broadcastEmail(b *models.EmailBroadcast, contactID string) SendEmailTask {
	return SendEmailTask{
		TemplateKey:    templates.KeyBroadcast,
		EmailKind:      models.EmailKindMarketing,
		IdempotencyKey: BroadcastEmailKey(b.ID, contactID),
		ContactID:      contactID,
		Topic:          b.Topic,
		BroadcastID:    b.ID,
	}
}

// BroadcastEmailKey is the idempotency key of a broadcast's email to one
// contact.
func BroadcastEmailKey(broadcastID, contactID string) string {
	return "broadcast:" + broadcastID + ":" + contactID
}

// BroadcastTestKey is the idempotency key of a broadcast's nth test email.
func BroadcastTestKey(broadcastID string, n int) string {
	return fmt.Sprintf("broadcast-test:%s:%d", broadcastID, n)
}

func childJob(a JobArgs) (ChildJob, error) {
	raw, err := json.Marshal(a)
	if err != nil {
		return ChildJob{}, err
	}
	return ChildJob{Kind: a.Kind(), Args: raw}, nil
}

// EnqueueBroadcastDispatchTx queues a broadcast's first dispatch page for at,
// inside tx, under the outbox row t.RunID: the row names the run, so a cancel
// can withdraw it.
func (e *Enqueuer) EnqueueBroadcastDispatchTx(ctx context.Context, tx *sql.Tx, t BroadcastDispatchTask, at time.Time) error {
	if e == nil || e.outbox == nil {
		return fmt.Errorf("jobs: no enqueuer for %s", t.Kind())
	}
	req, err := enqueueRequest(t, &EnqueueOpts{ScheduledAt: at})
	if err != nil {
		return err
	}
	return e.outbox.WriteTxAs(ctx, tx, t.RunID, t.Kind(), req)
}

// WithdrawTx takes back the job queued under outbox row id, inside tx: a row
// not yet delivered is deleted. It returns river-service's job id for a
// delivered row (0 for none), for the caller to cancel there.
func (e *Enqueuer) WithdrawTx(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	if e == nil || e.outbox == nil || id == "" {
		return 0, nil
	}
	return e.outbox.Withdraw(ctx, tx, id)
}

// EnqueueEmails queues emails, failing when nothing is wired to send them.
func (e *Enqueuer) EnqueueEmails(ctx context.Context, emails []SendEmailTask) error {
	for _, t := range emails {
		if err := e.enqueue(ctx, t, nil); err != nil {
			return err
		}
	}
	return nil
}
