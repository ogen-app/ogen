package marketing

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/email/broadcast"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/jobs/queues"
)

// Check levels. Only an error stops scheduling.
const (
	CheckOK      = "ok"
	CheckWarning = "warning"
	CheckError   = "error"
)

// Check is one review check of a broadcast.
type Check struct {
	Key, Level, Message, BlockID string
}

// BroadcastReview is the checks a broadcast must pass, who it reaches, and its size.
type BroadcastReview struct {
	Checks []Check
	Reach  repository.BroadcastReach
	Size   int
}

// previewAddress addresses a preview filled for nobody in particular.
const previewAddress = "preview@getogen.com"

// Review runs the checks Schedule runs, without scheduling.
func (s *Broadcasts) Review(ctx context.Context, id string) (BroadcastReview, error) {
	b, err := s.d.Repo.Get(ctx, id)
	if err != nil {
		return BroadcastReview{}, err
	}
	return s.review(ctx, b)
}

func (s *Broadcasts) review(ctx context.Context, b *models.EmailBroadcast) (BroadcastReview, error) {
	var out BroadcastReview
	checks := []func(context.Context, *models.EmailBroadcast, *BroadcastReview) error{
		s.checkContent, s.checkTopic, s.checkAudience, s.checkSender,
	}
	for _, check := range checks {
		if err := check(ctx, b, &out); err != nil {
			return BroadcastReview{}, err
		}
	}
	return out, nil
}

func (r *BroadcastReview) add(key, level, message, blockID string) {
	r.Checks = append(r.Checks, Check{Key: key, Level: level, Message: message, BlockID: blockID})
}

// checkContent checks the subject and the document, renders it for its
// size, and warns about images with no alt text.
func (s *Broadcasts) checkContent(ctx context.Context, b *models.EmailBroadcast, r *BroadcastReview) error {
	if b.Subject == "" {
		r.add("content", CheckError, "The email has no subject.", "")
	}
	doc, err := broadcast.Parse(b.Content)
	if err == nil {
		err = broadcast.Validate(doc)
	}
	if bad, ok := errors.AsType[*broadcast.Error](err); ok {
		r.add("content", CheckError, bad.Error(), bad.BlockID)
		return nil
	}
	if err != nil {
		return err
	}
	if len(doc) == 0 {
		r.add("content", CheckError, "The email is empty.", "")
		return nil
	}
	out, err := s.d.Mail.RenderBroadcast(ctx, b, doc, previewAddress, broadcast.Recipient{}, "")
	if err != nil {
		if broadcast.IsInvalid(err) {
			r.add("content", CheckError, err.Error(), "")
			return nil
		}
		r.add("sender", CheckError, "Ogen can't sign the unsubscribe link: "+err.Error(), "")
		return nil
	}
	r.Size = out.Size
	switch {
	case out.Size > broadcast.GmailClipBytes:
		r.add("size", CheckWarning, fmt.Sprintf("%d KB: Gmail clips emails over 102 KB.", out.Size/1024), "")
	case out.Size >= broadcast.WarnBytes:
		r.add("size", CheckWarning, fmt.Sprintf("%d KB of Gmail’s 102 KB.", out.Size/1024), "")
	default:
		r.add("size", CheckOK, fmt.Sprintf("%d KB of Gmail’s 102 KB.", out.Size/1024), "")
	}
	for _, id := range missingAlt(doc) {
		r.add("image_alt", CheckWarning, "An image has no alt text.", id)
	}
	return nil
}

// missingAlt lists the blocks showing an image with no alt text.
func missingAlt(doc broadcast.Document) []string {
	var out []string
	doc.Walk(func(b *broadcast.Block) {
		pairs := map[string]string{"url": "alt", "imageUrl": "imageAlt", "leftImageUrl": "leftImageAlt", "rightImageUrl": "rightImageAlt"}
		if b.Type != "image" {
			delete(pairs, "url")
		}
		for src, alt := range pairs {
			if s, _ := b.Props[src].(string); s != "" {
				if a, _ := b.Props[alt].(string); strings.TrimSpace(a) == "" {
					out = append(out, b.ID)
					return
				}
			}
		}
	})
	return out
}

func (s *Broadcasts) checkTopic(ctx context.Context, b *models.EmailBroadcast, r *BroadcastReview) error {
	if b.Topic == "" {
		r.add("topic", CheckError, "Pick the topic it is sent as.", "")
		return nil
	}
	t, err := s.d.Topics.Get(ctx, b.Topic)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !t.Active()) {
		r.add("topic", CheckError, "The topic "+b.Topic+" is archived or gone.", "")
		return nil
	}
	if err != nil {
		return err
	}
	r.add("topic", CheckOK, t.Name+": named in the footer, whose unsubscribe link turns only this topic off.", "")
	return nil
}

func (s *Broadcasts) checkAudience(ctx context.Context, b *models.EmailBroadcast, r *BroadcastReview) error {
	if b.AudienceID == "" {
		r.add("audience", CheckError, "Pick an audience.", "")
		return nil
	}
	a, err := s.d.Audiences.Get(ctx, b.AudienceID)
	if errors.Is(err, sql.ErrNoRows) {
		r.add("audience", CheckError, "The audience is gone.", "")
		return nil
	}
	if err != nil {
		return err
	}
	if r.Reach, err = s.d.Contacts.BroadcastReach(ctx, b.AudienceID, b.Topic); err != nil {
		return err
	}
	if r.Reach.Reachable == 0 {
		r.add("audience", CheckError, fmt.Sprintf("Nobody in %s would get it.", a.Name), "")
		return nil
	}
	r.add("audience", CheckOK, fmt.Sprintf("%d of %d in %s will get it.", r.Reach.Reachable, r.Reach.Total, a.Name), "")
	return nil
}

func (s *Broadcasts) checkSender(_ context.Context, b *models.EmailBroadcast, r *BroadcastReview) error {
	m := s.d.Mail
	msg := "From " + s.From(b)
	if reply := cmp.Or(b.ReplyTo, m.ReplyTo); reply != "" {
		msg += "; replies go to " + reply
	}
	r.add("sender", CheckOK, msg+".", "")
	return nil
}

// From is the From header the broadcast is sent with.
func (s *Broadcasts) From(b *models.EmailBroadcast) string {
	return queues.FromWithName(cmp.Or(s.d.Mail.MarketingFrom, s.d.Mail.From), b.FromName)
}

// PreviewInput is what to preview: a saved broadcast, filled for a contact.
// Each non-nil override replaces the saved field, an empty value included,
// so a cleared field previews as cleared; a nil one keeps the saved value.
type PreviewInput struct {
	ID, ContactID                            string
	ContentJSON, Topic, PreviewText, Subject *string
}

// Preview is a broadcast rendered as one contact gets it.
type Preview struct {
	Subject string
	broadcast.Rendered
}

// Preview renders a broadcast, or unsaved edits of one, with the send's
// renderer. ErrInvalid wraps an invalid document.
func (s *Broadcasts) Preview(ctx context.Context, in PreviewInput) (Preview, error) {
	b := &models.EmailBroadcast{}
	if in.ID != "" {
		saved, err := s.d.Repo.Get(ctx, in.ID)
		if err != nil {
			return Preview{}, err
		}
		b = saved
	}
	override(&b.Topic, in.Topic)
	override(&b.PreviewText, in.PreviewText)
	override(&b.Subject, in.Subject)
	var doc broadcast.Document
	if in.ContentJSON != nil {
		var err error
		if doc, err = broadcast.Parse([]byte(*in.ContentJSON)); err != nil {
			return Preview{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
		}
	}
	address, rcpt := previewAddress, broadcast.Recipient{}
	if in.ContactID != "" {
		c, err := s.d.Contacts.GetByID(ctx, in.ContactID)
		if err != nil {
			return Preview{}, err
		}
		if rcpt, err = s.d.Mail.BroadcastRecipient(ctx, c); err != nil {
			return Preview{}, err
		}
		address = c.Email
	}
	out, err := s.d.Mail.RenderBroadcast(ctx, b, doc, address, rcpt, "")
	if broadcast.IsInvalid(err) {
		return Preview{}, fmt.Errorf("%w: %s", ErrInvalid, err.Error())
	}
	return Preview{Subject: b.Subject, Rendered: out.Rendered}, err
}

// override sets *field to *v when v is present.
func override(field, v *string) {
	if v != nil {
		*field = *v
	}
}
