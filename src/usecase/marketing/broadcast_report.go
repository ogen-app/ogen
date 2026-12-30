package marketing

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// The report's opens chart: the first 48 hours, in two-hour buckets.
const (
	openBucket  = 2 * time.Hour
	openBuckets = 24
	reportLinks = 50
)

// Report is what a broadcast did, from its email log.
type Report struct {
	Broadcast *models.EmailBroadcast
	Funnel    repository.BroadcastFunnel
	// Opens are the first opens per two hours from OpensFrom, the start.
	OpensFrom time.Time
	Opens     []int
	Links     []LinkReport
	Tiers     []repository.TierFunnel
	// Previous is the last broadcast before it as the same topic; nil for
	// none.
	Previous       *models.EmailBroadcast
	PreviousFunnel repository.BroadcastFunnel
}

// LinkReport is one link's clicks, labelled with the words and block that
// show it when the email still has the link.
type LinkReport struct {
	URL, Label string
	Clicks     int
}

// Report reads what the broadcast did. A broadcast that hasn't started has
// an empty report.
func (s *Broadcasts) Report(ctx context.Context, id string) (*Report, error) {
	b, err := s.d.Repo.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &Report{Broadcast: b}
	if out.Funnel, err = s.d.Report.Funnel(ctx, id); err != nil {
		return nil, err
	}
	if b.StartedAt != nil {
		out.OpensFrom = *b.StartedAt
		if out.Opens, err = s.d.Report.FirstOpens(ctx, id, out.OpensFrom, openBucket, openBuckets); err != nil {
			return nil, err
		}
	}
	if out.Links, err = s.linkReport(ctx, b); err != nil {
		return nil, err
	}
	if out.Tiers, err = s.d.Report.Tiers(ctx, id); err != nil {
		return nil, err
	}
	prev, err := s.d.Report.Previous(ctx, b)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	default:
		out.Previous = prev
		if out.PreviousFunnel, err = s.d.Report.Funnel(ctx, prev.ID); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// linkReport counts the clicked links and labels each from the email's own
// links, rendered as the send renders them.
func (s *Broadcasts) linkReport(ctx context.Context, b *models.EmailBroadcast) ([]LinkReport, error) {
	counts, err := s.d.Report.Links(ctx, b.ID, reportLinks)
	if err != nil || len(counts) == 0 {
		return nil, err
	}
	labels := map[string]string{}
	if rendered, err := s.d.Mail.RenderBroadcast(ctx, b, nil, previewAddress, broadcast.Recipient{}, ""); err == nil {
		for _, l := range rendered.Links {
			if _, seen := labels[l.URL]; !seen {
				labels[l.URL] = l.Label
			}
		}
	}
	out := make([]LinkReport, 0, len(counts))
	for _, c := range counts {
		out = append(out, LinkReport{URL: c.URL, Label: labels[c.URL], Clicks: c.Clicks})
	}
	return out, nil
}
