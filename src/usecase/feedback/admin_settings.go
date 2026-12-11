package feedback

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/templates"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/kernel/logging"
)

// Settings limits.
const (
	minRetentionDays = 30
	maxRetentionDays = 365
	maxSignAsRunes   = 60
	// defaultInsightsRange is the range Insights reads when it names none.
	defaultInsightsRange = 30 * 24 * time.Hour
)

// promptKeys are the prompts settings can switch.
var promptKeys = []string{PromptFirstPost, PromptFirstCampaign, PromptDay14}

// Settings reads the feedback settings.
func (a *Admin) Settings(ctx context.Context) (models.FeedbackSettings, error) {
	return a.settings.Settings(ctx)
}

// UpdateSettings validates and replaces the feedback settings. A prompt the
// update doesn't name is switched off.
func (a *Admin) UpdateSettings(ctx context.Context, s models.FeedbackSettings, actor Actor) (models.FeedbackSettings, error) {
	if err := checkActor(actor); err != nil {
		return models.FeedbackSettings{}, err
	}
	prompts := make(map[string]bool, len(promptKeys))
	for _, k := range promptKeys {
		prompts[k] = false
	}
	for k, on := range s.Prompts {
		if !slices.Contains(promptKeys, k) {
			return models.FeedbackSettings{}, invalid("prompts", "unknown prompt %q", k)
		}
		prompts[k] = on
	}
	s.Prompts = prompts
	if s.AttachmentRetentionDays < minRetentionDays || s.AttachmentRetentionDays > maxRetentionDays {
		return models.FeedbackSettings{}, invalid("attachment_retention_days", "must be 30 to 365")
	}
	s.SignAs = strings.TrimSpace(s.SignAs)
	if !strings.Contains(s.SignAs, "{first_name}") || utf8.RuneCountInString(s.SignAs) > maxSignAsRunes {
		return models.FeedbackSettings{}, invalid("sign_as", "must contain {first_name} and be at most 60 characters")
	}
	adminWrites.Add("update_settings", 1)
	return a.repo.UpdateSettings(ctx, s)
}

// Insights reads the inbox's numbers; a zero To is now, a zero From 30 days
// before To.
func (a *Admin) Insights(ctx context.Context, f repository.FeedbackInsightsFilter) (repository.FeedbackInsights, error) {
	if f.To.IsZero() {
		f.To = time.Now().UTC()
	}
	if f.From.IsZero() {
		f.From = f.To.Add(-defaultInsightsRange)
	}
	if !f.From.Before(f.To) {
		return repository.FeedbackInsights{}, invalid("from", "must be before to")
	}
	for _, t := range f.Types {
		if !models.FeedbackType(t).Valid() {
			return repository.FeedbackInsights{}, invalid("types", "unknown type %q", t)
		}
	}
	return a.repo.Insights(ctx, f)
}

// Reply email sweep.
const (
	// ReplyEmailAfter is how long a reply goes unseen before its tester is
	// emailed about it.
	ReplyEmailAfter = 24 * time.Hour
	replyEmailBatch = 500
)

// ReplyEmailer queues feedback emails on their own; *queues.Enqueuer
// implements it.
type ReplyEmailer interface {
	EnqueueFeedbackEmail(ctx context.Context, userID, tenantID, templateKey, key string, view models.FeedbackEmailView) error
}

// ReplyEmails emails testers about replies they haven't opened within
// ReplyEmailAfter: one email per tester per sweep, listing the items, each
// with its latest reply. An item is emailed again only after a newer reply.
type ReplyEmails struct {
	repo   repository.FeedbackAdminRepository
	emails ReplyEmailer
	appURL string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// NewReplyEmails returns the sweep.
func NewReplyEmails(repo repository.FeedbackAdminRepository, emails ReplyEmailer, appURL string) *ReplyEmails {
	return &ReplyEmails{repo: repo, emails: emails, appURL: strings.TrimRight(appURL, "/")}
}

// Sweep sends one batch. A tester whose email can't be queued is left for
// the next sweep.
func (s *ReplyEmails) Sweep(ctx context.Context) error {
	if s == nil || s.repo == nil || s.emails == nil {
		return nil
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	rows, err := s.repo.RepliesAwaitingEmail(ctx, now().Add(-ReplyEmailAfter), replyEmailBatch)
	if err != nil {
		return err
	}
	type group struct {
		key      recipientKey
		sent     map[string]time.Time
		replyIDs []string
		items    []models.FeedbackEmailItem
	}
	var order []recipientKey
	groups := map[recipientKey]*group{}
	for _, r := range rows {
		k := recipientKey{r.MemberID, r.TenantID}
		g, ok := groups[k]
		if !ok {
			g = &group{key: k, sent: map[string]time.Time{}}
			groups[k] = g
			order = append(order, k)
		}
		g.sent[r.ID] = r.ReplyAt
		g.replyIDs = append(g.replyIDs, r.ReplyID)
		g.items = append(g.items, models.FeedbackEmailItem{
			DisplayID: r.DisplayID(), Title: Title(r.Message), Label: StatusLabel(r.Status, r.Type),
			Message: r.ReplyBody, MessageAuthor: r.ReplyAuthorLabel, URL: s.appURL + "/feedback/" + r.ID,
		})
	}
	for _, k := range order {
		g := groups[k]
		key := "feedback_reply:" + k.userID + ":" + strings.Join(g.replyIDs, ",")
		if err := s.emails.EnqueueFeedbackEmail(ctx, k.userID, k.tenantID, templates.KeyFeedbackReply, key, models.FeedbackEmailView{Items: g.items}); err != nil {
			slog.WarnContext(ctx, "feedback reply email not queued; next sweep retries", logging.AttrComponent, "feedback",
				"user_id", k.userID, logging.AttrError, err)
			continue
		}
		notifications.Add("email."+templates.KeyFeedbackReply, 1)
		if err := s.repo.MarkReplyEmailSent(ctx, g.sent); err != nil {
			return err
		}
	}
	return nil
}
