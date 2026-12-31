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
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/outbox"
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

// BroadcastProgress moves a broadcast through sending. Each is a no-op
// unless runID is the broadcast's current run.
type BroadcastProgress interface {
	BroadcastReader
	// ClaimPage reports whether a page of runID may go ahead, turning a
	// scheduled broadcast to sending with reach as who it reached then.
	ClaimPage(ctx context.Context, id, runID string, at time.Time, reach *models.BroadcastReach) (bool, error)
	// RecordPage records ids as the page after cursor, once, and returns
	// the page's contacts: ids, or those an earlier attempt recorded.
	RecordPage(ctx context.Context, id, runID, cursor string, ids []string) ([]string, error)
	// FinishSending turns a sending broadcast to sent.
	FinishSending(ctx context.Context, id, runID string, at time.Time) error
}

// BroadcastRecipients pages the contacts a broadcast reaches now.
type BroadcastRecipients interface {
	// ReachableIDs returns, in id order after after, up to limit contacts of
	// the audience who are confirmed, not suppressed and have topic on.
	ReachableIDs(ctx context.Context, audienceID, topic, after string, limit int) ([]string, error)
	// BroadcastReach counts who the audience reaches as topic, and who it
	// leaves out and why.
	BroadcastReach(ctx context.Context, audienceID, topic string) (models.BroadcastReach, error)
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
	if b.Status != models.BroadcastScheduled && b.Status != models.BroadcastSending && b.Status != models.BroadcastSent {
		return nil, "skipped_" + string(b.Status), nil
	}
	now := clock(d.Now)
	// The first page records who the audience leaves out, which no email
	// log will. A sending or sent broadcast is a later page, or the last one
	// running again because its children weren't queued: the keys stop a
	// repeat.
	var reach *models.BroadcastReach
	if b.Status == models.BroadcastScheduled {
		r, err := d.Audiences.BroadcastReach(ctx, b.AudienceID, b.Topic)
		if err != nil {
			return nil, "", err
		}
		reach = &r
	}
	// The claim re-checks the run and status in the same statement that
	// starts the send, so a cancel between the read above and here stops
	// this page: once sending, a broadcast can't be cancelled.
	ok, err := d.Store.ClaimPage(ctx, b.ID, t.RunID, now, reach)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, "skipped_superseded", nil
	}
	ids, err := p.pageContacts(ctx, b, t)
	if errors.Is(err, repository.ErrBroadcastState) {
		return nil, "skipped_superseded", nil
	}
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

// pageContacts is who a page sends to. A page that runs again, because its
// children weren't queued or two attempts overlapped, gets the contacts its
// first attempt recorded rather than counting the audience again, so it
// queues the same emails, ends at the same contact and is counted once.
func (p *BroadcastDispatchProcessor) pageContacts(ctx context.Context, b *models.EmailBroadcast, t BroadcastDispatchTask) ([]string, error) {
	if b.PageCursor != nil && *b.PageCursor == t.Cursor {
		return b.PageContacts, nil
	}
	ids, err := p.Deps.Audiences.ReachableIDs(ctx, b.AudienceID, b.Topic, t.Cursor, broadcastPageSize)
	if err != nil {
		return nil, err
	}
	return p.Deps.Store.RecordPage(ctx, b.ID, t.RunID, t.Cursor, ids)
}

// broadcastEmail is one contact's copy of a broadcast in its current run.
// The worker loads the contact and the broadcast when it sends, so both are
// current, and skips the email if the broadcast is in another run by then.
func broadcastEmail(b *models.EmailBroadcast, contactID string) SendEmailTask {
	return SendEmailTask{
		TemplateKey:    templates.KeyBroadcast,
		EmailKind:      models.EmailKindMarketing,
		IdempotencyKey: BroadcastEmailKey(b.ID, contactID),
		ContactID:      contactID,
		Topic:          b.Topic,
		BroadcastID:    b.ID,
		Vars:           map[string]string{VarBroadcastRun: b.OutboxID},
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

// EnqueueEmails queues emails in one transaction, so a failure queues none
// of them and the caller can try the whole batch again without sending any
// twice. It fails when nothing is wired to send them.
func (e *Enqueuer) EnqueueEmails(ctx context.Context, emails []SendEmailTask) error {
	if e == nil || e.outbox == nil {
		return fmt.Errorf("jobs: no enqueuer for %s", SendEmailQueue)
	}
	jobs := make([]outbox.Job, 0, len(emails))
	for _, t := range emails {
		req, err := enqueueRequest(t, nil)
		if err != nil {
			return err
		}
		jobs = append(jobs, outbox.Job{Kind: t.Kind(), Req: req})
	}
	return e.outbox.WriteAll(ctx, jobs)
}
