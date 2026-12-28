// Package withdraw removes posts from Ogen together with their copies queued in
// Zernio: deleting a post, and deleting a campaign, which unschedules its
// posts. Each Ogen change commits in the same transaction as the
// withdraw_zernio_post tasks it needs, so nothing Ogen has dropped can stay
// queued to publish.
package withdraw

import (
	"context"
	"database/sql"
	"errors"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
	"github.com/ogen-app/ogen/src/kernel/activity"
	"github.com/ogen-app/ogen/src/usecase/piece"
	"github.com/ogen-app/ogen/src/usecase/post_actions/logs"
)

// ErrPublished refuses deleting a published post: it is live on the network,
// and its row anchors the post's analytics.
var ErrPublished = errors.New("a published post can't be deleted")

// Enqueuer queues a Zernio withdrawal inside a transaction. *queues.Enqueuer
// satisfies it.
type Enqueuer interface {
	EnqueueWithdrawTx(ctx context.Context, tx *sql.Tx, task queues.WithdrawZernioPostTask) error
}

// Service deletes posts and campaigns. DB and Jobs are required for the
// Zernio side; Logs is optional (nil skips the audit entries), and so is
// Activity (a nil recorder records nothing).
type Service struct {
	db        *bun.DB
	posts     repository.PostRepository
	campaigns repository.CampaignRepository
	logs      repository.PostLogRepository
	jobs      Enqueuer
	activity  *activity.Recorder
	pieces    *piece.Service
}

// WithPieces makes a deleted post leave its set first, in the delete's
// transaction: the original role is handed on, or the set dissolved.
func (s *Service) WithPieces(pieces *piece.Service) *Service {
	s.pieces = pieces
	return s
}

// New builds the service.
func New(db *bun.DB, posts repository.PostRepository, campaigns repository.CampaignRepository, postLogs repository.PostLogRepository, jobs Enqueuer, rec *activity.Recorder) *Service {
	return &Service{db: db, posts: posts, campaigns: campaigns, logs: postLogs, jobs: jobs, activity: rec}
}

// DeletePost deletes post and, when it is scheduled with a copy queued in
// Zernio, queues that copy's withdrawal in the same transaction. A scheduled
// post whose submit is still in flight has no copy yet; the submit worker
// withdraws the one it creates once it finds the row gone. Other statuses hold
// nothing queued: a failed post's Zernio copy is either finished (it may be a
// partial publish) or already being withdrawn by the reconciler. A published
// post is refused with ErrPublished. Reports false when the post was already
// gone.
//
// Every decision is made on the row the delete itself removed, not on post: a
// schedule or publish landing after the caller loaded post would otherwise go
// unseen, and the delete would leave its Zernio copy queued or drop a live
// post.
//
// A post in a set leaves it in the same transaction, before the row goes: its
// set hands the original role on, or dissolves. A delete rolled back leaves
// the set as it was.
//
// A delete records a post_deleted activity event, from source (see the
// activity.Source* constants), naming the post's campaign: with the row gone,
// it is how the activity report counts the deletes.
func (s *Service) DeletePost(ctx context.Context, post *models.Post, actor, source string) (bool, error) {
	if post.Status == models.PostStatusPublished {
		return false, ErrPublished
	}
	var removed *models.Post
	var left *piece.Change
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if s.pieces != nil {
			var err error
			if left, err = s.pieces.LeaveTx(ctx, tx, post.ID, actor); err != nil {
				return err
			}
		}
		row, err := s.posts.DeleteTx(ctx, tx, post.ID)
		if err != nil || row == nil {
			return err
		}
		if row.Status == models.PostStatusPublished {
			return ErrPublished // rolls the delete back
		}
		removed = row
		if row.Status != models.PostStatusScheduled || row.PublisherPostID == "" {
			return nil
		}
		return s.jobs.EnqueueWithdrawTx(ctx, tx.Tx, queues.WithdrawZernioPostTask{
			PublisherPostID: row.PublisherPostID,
			PostID:          row.ID,
			TenantID:        row.TenantID,
			Reason:          queues.WithdrawReasonPostDeleted,
			Actor:           actor,
		})
	})
	if err != nil || removed == nil {
		return false, err
	}
	if s.pieces != nil {
		s.pieces.Publish(left, actor)
	}
	s.activity.Record(ctx, activity.CategoryPost, repository.ActivityPostDeleted,
		activity.WithSource(source), activity.WithEntity("post", removed.ID), activity.WithStatus(string(removed.Status)),
		activity.WithPayload(map[string]any{"campaign_id": removed.CampaignID, "platform_id": removed.PlatformID}))
	return true, nil
}

// DeleteCampaign soft-deletes the campaign and unschedules its posts: each
// scheduled or manually-scheduled post goes back to draft, and every one that
// Zernio holds is withdrawn. Archived campaigns are not affected by this; an
// archive keeps its schedule. Returns whether the campaign existed and how
// many posts were unscheduled.
func (s *Service) DeleteCampaign(ctx context.Context, campaignID, actor string) (bool, int, error) {
	var (
		deleted     bool
		unscheduled int
	)
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		deleted, err = s.campaigns.DeleteTx(ctx, tx, campaignID)
		if err != nil || !deleted {
			return err
		}
		posts, err := s.posts.UnscheduleByCampaignTx(ctx, tx, campaignID)
		if err != nil {
			return err
		}
		for i := range posts {
			if err := s.unscheduled(ctx, tx, &posts[i], actor); err != nil {
				return err
			}
		}
		unscheduled = len(posts)
		return nil
	})
	return deleted, unscheduled, err
}

// unscheduled records one post the campaign delete moved to draft and queues
// the withdrawal of its Zernio copy.
func (s *Service) unscheduled(ctx context.Context, tx bun.Tx, post *models.Post, actor string) error {
	if s.logs != nil {
		id, err := models.NewID()
		if err != nil {
			return err
		}
		from, to := post.Status, models.PostStatusDraft
		if err := s.logs.AppendTx(ctx, tx, &models.PostLog{
			ID:         id,
			PostID:     post.ID,
			EventType:  models.PostLogEventStateTransition,
			Actor:      actor,
			FromStatus: &from,
			ToStatus:   &to,
			Summary:    "campaign deleted: post unscheduled",
			Payload: logs.MarshalCapped(map[string]string{
				"reason":            queues.WithdrawReasonCampaignDeleted,
				"publisher_post_id": post.PublisherPostID,
			}),
		}); err != nil {
			return err
		}
	}
	if post.PublisherPostID == "" {
		return nil
	}
	return s.jobs.EnqueueWithdrawTx(ctx, tx.Tx, queues.WithdrawZernioPostTask{
		PublisherPostID: post.PublisherPostID,
		PostID:          post.ID,
		TenantID:        post.TenantID,
		Reason:          queues.WithdrawReasonCampaignDeleted,
		Actor:           actor,
	})
}
