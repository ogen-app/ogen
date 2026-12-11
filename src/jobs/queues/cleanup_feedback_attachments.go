package queues

import (
	"context"
	"log/slog"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/infra/storage"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/feedback"
)

// CleanupFeedbackAttachmentsQueue deletes the files attached to feedback once
// they are older than the retention in the feedback settings, and files
// uploaded but never sent. river-service runs it daily.
const CleanupFeedbackAttachmentsQueue = "cleanup_feedback_attachments"

const (
	cleanupFeedbackAttachmentsComp = "jobs.cleanup_feedback_attachments"
	cleanupFeedbackBatch           = 500
	defaultFeedbackOrphanAfter     = 24 * time.Hour
)

// CleanupFeedbackAttachmentsTask is a marker payload.
type CleanupFeedbackAttachmentsTask struct{}

// Kind implements JobArgs.
func (CleanupFeedbackAttachmentsTask) Kind() string { return CleanupFeedbackAttachmentsQueue }

// CleanupFeedbackAttachmentsProcessor settles one batch of each kind per
// tick: sent files past retention are deleted and marked purged (the row
// stays, so Harbor can say so), unsent ones are deleted with their row. A nil
// Repo or Storage makes the tick a no-op.
type CleanupFeedbackAttachmentsProcessor struct {
	Repo    repository.FeedbackRepository
	Storage storage.Storage
	// OrphanAfter is how long an unsent file is kept; zero is 24h.
	OrphanAfter time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

func newCleanupFeedbackAttachments(d Deps) *CleanupFeedbackAttachmentsProcessor {
	return &CleanupFeedbackAttachmentsProcessor{Repo: d.FeedbackRepo, Storage: d.Zernio.Storage, OrphanAfter: d.FeedbackOrphanAfter}
}

// Process runs one tick across every tenant. A file that fails is logged and
// left for the next tick.
func (p *CleanupFeedbackAttachmentsProcessor) Process(ctx context.Context, _ CleanupFeedbackAttachmentsTask) error {
	if p.Repo == nil || p.Storage == nil {
		return nil
	}
	ctx = tenantctx.WithSystem(ctx)
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	settings, err := p.Repo.Settings(ctx)
	if err != nil {
		return err
	}
	retention := time.Duration(settings.AttachmentRetentionDays) * 24 * time.Hour
	expired, err := p.Repo.AttachmentsToPurge(ctx, now().Add(-retention), cleanupFeedbackBatch)
	if err != nil {
		return err
	}
	orphanAfter := p.OrphanAfter
	if orphanAfter <= 0 {
		orphanAfter = defaultFeedbackOrphanAfter
	}
	orphans, err := p.Repo.OrphanAttachments(ctx, now().Add(-orphanAfter), cleanupFeedbackBatch)
	if err != nil {
		return err
	}
	purged := p.settle(ctx, expired, p.Repo.PurgeAttachment)
	deleted := p.settle(ctx, orphans, p.Repo.DeleteOrphanAttachment)
	if purged+deleted > 0 {
		slog.InfoContext(ctx, "feedback attachments cleaned", logging.AttrComponent, cleanupFeedbackAttachmentsComp,
			"purged", purged, "orphans_deleted", deleted)
	}
	return nil
}

type attachmentSettler func(context.Context, *models.FeedbackAttachment, func(context.Context) error) (bool, error)

// settle runs settler on each attachment, deleting its storage folder under
// the row's lock, and counts the ones it settled.
func (p *CleanupFeedbackAttachmentsProcessor) settle(ctx context.Context, atts []models.FeedbackAttachment, settler attachmentSettler) int {
	n := 0
	for i := range atts {
		a := &atts[i]
		ok, err := settler(ctx, a, func(ctx context.Context) error {
			return p.Storage.DeletePrefix(ctx, feedback.KeyPrefix(ctx, a.ID))
		})
		if err != nil {
			slog.WarnContext(ctx, "feedback attachment not cleaned", logging.AttrComponent, cleanupFeedbackAttachmentsComp,
				"attachment_id", a.ID, logging.AttrError, err)
			continue
		}
		if ok {
			n++
		}
	}
	return n
}
