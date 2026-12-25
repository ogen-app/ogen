package queues

import (
	"context"
	"time"

	"github.com/ogen-app/ogen/src/kernel/tenantctx"
)

// MaintenanceTasks returns the sweeps river-service schedules and ogen runs
// whole, keyed by kind (jobrpc.v1 MaintenanceService). They only touch ogen's
// own tables and storage. Each runs across tenants, under its own timeout.
func MaintenanceTasks(d Deps) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		CleanupPostLogsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newCleanupPostLogs(d).Process(ctx, CleanupPostLogsTask{})
		}),
		CleanupNotificationsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newCleanupNotifications(d).Process(ctx, CleanupNotificationsTask{})
		}),
		CleanupLoginSecurityQueue: sweep(time.Minute, func(ctx context.Context) error {
			return newCleanupLoginSecurity(d).Process(ctx, CleanupLoginSecurityTask{})
		}),
		CleanupPluginPairingsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newCleanupPluginPairings(d).Process(ctx, CleanupPluginPairingsTask{})
		}),
		SweepPendingUploadsQueue: sweep(5*time.Minute, func(ctx context.Context) error {
			return newSweepPendingUploads(d).Process(ctx, SweepPendingUploadsTask{})
		}),
		CleanupFeedbackAttachmentsQueue: sweep(5*time.Minute, func(ctx context.Context) error {
			return newCleanupFeedbackAttachments(d).Process(ctx, CleanupFeedbackAttachmentsTask{})
		}),
		FeedbackReplyEmailsKind: sweep(time.Minute, func(ctx context.Context) error {
			if d.FeedbackReplyEmails == nil {
				return nil
			}
			return d.FeedbackReplyEmails.Sweep(ctx)
		}),
		CleanupEmailLogsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newCleanupEmailLogs(d).Process(ctx, CleanupEmailLogsTask{})
		}),
		CleanupZernioConnectSessionsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newCleanupZernioConnectSessions(d).Process(ctx, CleanupZernioConnectSessionsTask{})
		}),
		ReconcileScheduledPostsQueue: sweep(30*time.Second, func(ctx context.Context) error {
			return newReconcileScheduledPosts(d).Process(ctx, ReconcileScheduledPostsTask{})
		}),
		DetectManualPublishDueQueue: sweep(time.Minute, func(ctx context.Context) error {
			return newDetectManualPublishDue(d).Process(ctx, DetectManualPublishDueTask{})
		}),
		BackfillAssetAnalysesKind: sweep(5*time.Minute, func(ctx context.Context) error {
			return newBackfillAssetAnalyses(d).Process(ctx)
		}),
		BackfillDisplayCopiesKind: sweep(3*time.Minute, func(ctx context.Context) error {
			return backfillDisplayCopies(ctx, d.DisplayCopies)
		}),
		BillingWebhookSweepQueue: sweep(time.Minute, func(ctx context.Context) error {
			if d.Billing == nil {
				return nil
			}
			return d.Billing.SweepWebhookEvents(ctx)
		}),
		ExpireBrandDistillKind: sweep(time.Minute, func(ctx context.Context) error {
			return expireBrandDistills(ctx, d.BrandDistill)
		}),
		SweepConnectInvitesKind: sweep(time.Minute, func(ctx context.Context) error {
			if d.ConnectInvites == nil {
				return nil
			}
			return d.ConnectInvites.Sweep(ctx)
		}),
		AssessDuePostsKind: sweep(3*time.Minute, func(ctx context.Context) error {
			if d.QualityAuto == nil {
				return nil
			}
			return d.QualityAuto.Sweep(ctx)
		}),
	}
}

// SweepConnectInvitesKind is the sweep that delivers the notices a connect
// link's creator is still owed (connected, or a sign-in they can help fix)
// and tells them once that a link expired unused. river-service schedules it
// hourly.
const SweepConnectInvitesKind = "sweep_connect_invites"

// ConnectInviteSweeper runs the connect-link sweep; *connectinvite.Service
// implements it.
type ConnectInviteSweeper interface {
	Sweep(ctx context.Context) error
}

// FeedbackReplyEmailsKind is the sweep that emails testers about replies
// they haven't opened in a day. river-service schedules it every 15 minutes.
const FeedbackReplyEmailsKind = "feedback_reply_emails"

// FeedbackReplyEmailer sends the due reply emails; *feedback.ReplyEmails
// implements it.
type FeedbackReplyEmailer interface {
	Sweep(ctx context.Context) error
}

// AssessDuePostsKind is the sweep that runs the automatic post quality
// assessments whose checkpoint delay has passed. river-service schedules it
// every minute.
const AssessDuePostsKind = "assess_due_posts"

// QualitySweeper runs the due automatic quality assessments.
// *qualityauto.Service implements it.
type QualitySweeper interface {
	Sweep(ctx context.Context) error
}

// sweep runs one pass across tenants within timeout.
func sweep(timeout time.Duration, run func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(tenantctx.WithSystem(ctx), timeout)
		defer cancel()
		return run(ctx)
	}
}
