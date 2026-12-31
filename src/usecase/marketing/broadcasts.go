package marketing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/mail"
	"strings"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/sanity"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// Broadcast errors the RPCs map to status codes.
var (
	// ErrInvalid is input the broadcast can't take: a missing name, a
	// document that isn't a JSON array, a bad test address.
	ErrInvalid = errors.New("marketing: invalid broadcast input")
	// ErrNotReady is a schedule a blocking check refuses.
	ErrNotReady = errors.New("marketing: broadcast isn't ready to send")
	// ErrChanged is a schedule of a draft saved after it was reviewed.
	ErrChanged = errors.New("marketing: the draft changed while it was reviewed; review it again")
)

// maxTestEmails is how many addresses one test send may go to.
const maxTestEmails = 5

// BroadcastJobs queues a broadcast's jobs: its dispatch, inside the
// transaction that schedules it, and its test emails.
type BroadcastJobs interface {
	EnqueueBroadcastDispatchTx(ctx context.Context, tx *sql.Tx, t queues.BroadcastDispatchTask, at time.Time) error
	WithdrawTx(ctx context.Context, tx *sql.Tx, id string) (int64, error)
	EnqueueEmails(ctx context.Context, emails []queues.SendEmailTask) error
}

// JobCanceller cancels a job river-service already holds.
type JobCanceller interface {
	CancelJob(ctx context.Context, jobID int64) error
}

// Releases reads the website changelog's releases.
type Releases interface {
	Releases(ctx context.Context, limit int) ([]sanity.ReleaseSummary, error)
	Release(ctx context.Context, number int) (*sanity.Release, error)
}

// BroadcastsDeps wires Broadcasts.
type BroadcastsDeps struct {
	Repo      repository.EmailBroadcastRepository
	Report    repository.EmailBroadcastReportRepository
	Contacts  repository.EmailContactRepository
	Topics    repository.EmailTopicRepository
	Audiences repository.EmailAudienceRepository
	// Mail renders broadcasts as the send path does.
	Mail queues.EmailDeps
	Jobs BroadcastJobs
	// Cancel cancels a dispatch river-service already holds; nil leaves it
	// to find the broadcast cancelled when it runs.
	Cancel   JobCanceller
	Releases Releases
	Now      func() time.Time
}

// Broadcasts manages marketing broadcasts: drafts, review, test sends,
// scheduling and the report.
type Broadcasts struct {
	d BroadcastsDeps
}

// NewBroadcasts builds the service.
func NewBroadcasts(d BroadcastsDeps) *Broadcasts {
	if d.Now == nil {
		d.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Broadcasts{d: d}
}

// BroadcastInput is a draft's editable fields.
type BroadcastInput struct {
	Name, Label, Subject, PreviewText, FromName, ReplyTo, Topic, AudienceID string
	ContentJSON                                                             string
	// ReleaseNumber is the release a new draft is built from; an update
	// keeps the draft's own.
	ReleaseNumber int
}

// apply validates in and sets it on b.
func (in BroadcastInput) apply(b *models.EmailBroadcast) error {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return fmt.Errorf("%w: name is required", ErrInvalid)
	}
	if r := strings.TrimSpace(in.ReplyTo); r != "" {
		if _, err := mail.ParseAddress(r); err != nil {
			return fmt.Errorf("%w: reply_to isn't an address", ErrInvalid)
		}
	}
	content := json.RawMessage(strings.TrimSpace(in.ContentJSON))
	if len(content) == 0 {
		content = json.RawMessage("[]")
	}
	if _, err := broadcast.Parse(content); err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	b.Name, b.Label, b.Subject, b.PreviewText = name, strings.TrimSpace(in.Label), strings.TrimSpace(in.Subject), strings.TrimSpace(in.PreviewText)
	b.FromName, b.ReplyTo = strings.TrimSpace(in.FromName), strings.TrimSpace(in.ReplyTo)
	b.Topic, b.AudienceID = in.Topic, in.AudienceID
	b.Content, b.ContentVersion = content, models.BroadcastContentVersion
	return nil
}

// Create starts a draft.
func (s *Broadcasts) Create(ctx context.Context, in BroadcastInput, actor string) (*models.EmailBroadcast, error) {
	id, err := models.NewID()
	if err != nil {
		return nil, err
	}
	b := &models.EmailBroadcast{ID: id, Status: models.BroadcastDraft, ReleaseNumber: in.ReleaseNumber, CreatedBy: actor, UpdatedBy: actor}
	if err := in.apply(b); err != nil {
		return nil, err
	}
	if err := s.checkRefs(ctx, b); err != nil {
		return nil, err
	}
	if err := s.d.Repo.Create(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

// Update replaces a draft's fields. repository.ErrBroadcastState when it
// isn't a draft.
func (s *Broadcasts) Update(ctx context.Context, id string, in BroadcastInput, actor string) (*models.EmailBroadcast, error) {
	b := &models.EmailBroadcast{ID: id, UpdatedBy: actor}
	if err := in.apply(b); err != nil {
		return nil, err
	}
	if err := s.checkRefs(ctx, b); err != nil {
		return nil, err
	}
	if err := s.d.Repo.UpdateDraft(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

// checkRefs checks that the topic and audience a draft names exist.
func (s *Broadcasts) checkRefs(ctx context.Context, b *models.EmailBroadcast) error {
	if b.Topic != "" {
		if _, err := s.d.Topics.Get(ctx, b.Topic); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: unknown topic %q", ErrInvalid, b.Topic)
		} else if err != nil {
			return err
		}
	}
	if b.AudienceID != "" {
		if _, err := s.d.Audiences.Get(ctx, b.AudienceID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: unknown audience %q", ErrInvalid, b.AudienceID)
		} else if err != nil {
			return err
		}
	}
	return nil
}

// Delete deletes a draft.
func (s *Broadcasts) Delete(ctx context.Context, id string) error {
	return s.d.Repo.DeleteDraft(ctx, id)
}

// Schedule runs the checks and schedules the draft for at (zero is now).
// ErrNotReady wraps the first blocking check. The checks read the draft as
// it is now; scheduling then locks it and goes ahead only if it wasn't saved
// meanwhile, or answers ErrChanged so it is reviewed again. The checks run
// before the lock, so their reads never wait on a connection the lock holds.
func (s *Broadcasts) Schedule(ctx context.Context, id string, at time.Time, actor string) (*models.EmailBroadcast, []Check, error) {
	b, err := s.d.Repo.Get(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	if !b.Editable() {
		return nil, nil, repository.ErrBroadcastState
	}
	review, err := s.review(ctx, b)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range review.Checks {
		if c.Level == CheckError {
			return nil, review.Checks, fmt.Errorf("%w: %s", ErrNotReady, c.Message)
		}
	}
	if now := s.d.Now(); at.Before(now) {
		at = now
	}
	runID, err := models.NewID()
	if err != nil {
		return nil, nil, err
	}
	unchanged := func(_ context.Context, cur *models.EmailBroadcast) error {
		if !cur.UpdatedAt.Equal(b.UpdatedAt) {
			return ErrChanged
		}
		return nil
	}
	out, err := s.d.Repo.Schedule(ctx, id, runID, actor, at, unchanged, func(ctx context.Context, tx *sql.Tx) error {
		return s.d.Jobs.EnqueueBroadcastDispatchTx(ctx, tx, queues.BroadcastDispatchTask{BroadcastID: id, RunID: runID}, at)
	})
	if err != nil {
		return nil, review.Checks, err
	}
	return out, review.Checks, nil
}

// Cancel returns a scheduled broadcast to draft before it starts. A dispatch
// river-service already holds is cancelled there too; if that fails, the
// dispatch finds itself superseded when it runs and sends nothing.
func (s *Broadcasts) Cancel(ctx context.Context, id, actor string) (*models.EmailBroadcast, error) {
	var jobID int64
	b, err := s.d.Repo.Cancel(ctx, id, actor, func(ctx context.Context, tx *sql.Tx, outboxID string) error {
		var err error
		jobID, err = s.d.Jobs.WithdrawTx(ctx, tx, outboxID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if jobID != 0 && s.d.Cancel != nil {
		if err := s.d.Cancel.CancelJob(ctx, jobID); err != nil {
			slog.WarnContext(ctx, "broadcast cancel: river-service job not cancelled; its dispatch will find the broadcast cancelled",
				logging.AttrComponent, "marketing.broadcasts", "broadcast_id", id, logging.AttrError, err)
		}
	}
	return b, nil
}

// Stop stops a scheduled or sending broadcast: its emails not yet sent are
// skipped.
func (s *Broadcasts) Stop(ctx context.Context, id, actor string) (*models.EmailBroadcast, error) {
	return s.d.Repo.Stop(ctx, id, actor, s.d.Now())
}

// SendTest queues the saved broadcast to up to five addresses, filled for
// asContactID (empty: each address's own contact).
func (s *Broadcasts) SendTest(ctx context.Context, id string, emails []string, asContactID string) (int, error) {
	if len(emails) == 0 || len(emails) > maxTestEmails {
		return 0, fmt.Errorf("%w: send a test to 1 to %d addresses", ErrInvalid, maxTestEmails)
	}
	addrs := make([]string, 0, len(emails))
	for _, e := range emails {
		a, err := mail.ParseAddress(strings.TrimSpace(e))
		if err != nil {
			return 0, fmt.Errorf("%w: %q isn't an address", ErrInvalid, e)
		}
		addrs = append(addrs, a.Address)
	}
	b, err := s.d.Repo.Get(ctx, id)
	if err != nil {
		return 0, err
	}
	if err := s.validContent(b); err != nil {
		return 0, err
	}
	first, err := s.d.Repo.ReserveTestSends(ctx, id, len(addrs))
	if err != nil {
		return 0, err
	}
	tasks := make([]queues.SendEmailTask, 0, len(addrs))
	for i, a := range addrs {
		vars := map[string]string{queues.VarBroadcastID: id}
		if asContactID != "" {
			vars[queues.VarAsContactID] = asContactID
		}
		tasks = append(tasks, queues.SendEmailTask{
			ToEmail:        a,
			TemplateKey:    templates.KeyBroadcast,
			EmailKind:      models.EmailKindTransactional,
			IdempotencyKey: queues.BroadcastTestKey(id, first+i),
			Vars:           vars,
		})
	}
	if err := s.d.Jobs.EnqueueEmails(ctx, tasks); err != nil {
		return 0, err
	}
	return len(tasks), nil
}

// validContent is ErrInvalid wrapping the document's first problem.
func (s *Broadcasts) validContent(b *models.EmailBroadcast) error {
	doc, err := broadcast.Parse(b.Content)
	if err == nil {
		err = broadcast.Validate(doc)
	}
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return nil
}
