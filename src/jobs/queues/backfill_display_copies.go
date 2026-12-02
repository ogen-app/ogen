package queues

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
	"github.com/ogen-app/ogen/src/kernel/tenantctx"
	"github.com/ogen-app/ogen/src/usecase/displaycopy"
)

// BackfillDisplayCopiesKind is the sweep that renders the display copy of
// every image attachment that needs one and has none: those uploaded before
// copies existed, and those whose render failed at upload. river-service
// schedules it; once the backlog is empty a pass is one indexed query.
const BackfillDisplayCopiesKind = "backfill_display_copies"

const (
	// displayCopyBatch caps the images one pass renders.
	displayCopyBatch = 40
	// displayCopyWorkers is how many renders run at once, low so the sweep
	// never starves uploads of image-service.
	displayCopyWorkers = 2
	// displayCopyMaxFailures is how many failed renders an image gets before
	// the sweep stops trying it.
	displayCopyMaxFailures = 3
)

// DisplayCopyDeps are the sweep's dependencies. A nil Repo or Service makes
// it a no-op.
type DisplayCopyDeps struct {
	Repo    repository.DisplayCopyRepository
	Service *displaycopy.Service
}

// displayCopyCounts tallies one pass.
type displayCopyCounts struct {
	done, skipped, failed atomic.Int64
}

// backfillDisplayCopies renders one batch of the backlog. A failed render
// counts against the image; a pass that can't read the backlog fails, so the
// next tick retries.
func backfillDisplayCopies(ctx context.Context, d DisplayCopyDeps) error {
	if d.Repo == nil || d.Service == nil {
		return nil
	}
	atts, err := d.Repo.ListDisplayCopyBacklog(ctx, displaycopy.MaxLongEdge, displayCopyMaxFailures, displayCopyBatch)
	if err != nil {
		return err
	}
	if len(atts) == 0 {
		return nil
	}
	var (
		counts displayCopyCounts
		wg     sync.WaitGroup
	)
	work := make(chan *models.PostAttachment)
	for range min(displayCopyWorkers, len(atts)) {
		wg.Go(func() {
			for att := range work {
				backfillDisplayCopy(ctx, d, att, &counts)
			}
		})
	}
	// Images not started before the pass's timeout wait for the next one.
feed:
	for i := range atts {
		select {
		case work <- &atts[i]:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	wg.Wait()
	slog.InfoContext(ctx, "display copy backfill pass", logging.AttrComponent, "jobs.backfill_display_copies",
		"done", counts.done.Load(), "skipped", counts.skipped.Load(), "failed", counts.failed.Load())
	return nil
}

// backfillDisplayCopy renders one image's copy and records it, unless the
// attachment was deleted or got a copy meanwhile; then the copy is dropped,
// unless it is the one now recorded.
func backfillDisplayCopy(ctx context.Context, d DisplayCopyDeps, att *models.PostAttachment, counts *displayCopyCounts) {
	ctx = tenantctx.With(ctx, att.TenantID)
	log := func(msg string, err error) {
		slog.WarnContext(ctx, msg, logging.AttrComponent, "jobs.backfill_display_copies",
			"attachment_id", att.ID, "mime_type", att.MimeType, logging.AttrError, err)
	}
	key, err := d.Service.Render(ctx, att)
	if err != nil {
		counts.failed.Add(1)
		log("display copy render failed", err)
		if err := d.Repo.RecordDisplayCopyFailure(ctx, att.ID); err != nil {
			log("display copy failure not recorded", err)
		}
		return
	}
	set, err := d.Repo.SetDisplayCopy(ctx, att.ID, key)
	if err != nil {
		counts.failed.Add(1)
		log("display copy not recorded", err)
		_ = d.Service.Discard(ctx, key)
		return
	}
	if set {
		counts.done.Add(1)
		return
	}
	counts.skipped.Add(1)
	cur, err := d.Repo.GetByID(ctx, att.ID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && cur.ThumbnailS3Key != key) {
		_ = d.Service.Discard(ctx, key)
	}
}
