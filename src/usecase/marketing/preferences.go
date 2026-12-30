// Package marketing keeps marketing contacts' choices: which topics they get,
// and unsubscribing from everything. Every path that changes a choice (email
// links, the hosted preferences page, the in-app settings, Harbor) goes
// through Service so they all follow the same rules.
package marketing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// ErrUnknownTopic is a topic key that doesn't exist, or an archived topic
// being turned on.
var ErrUnknownTopic = errors.New("marketing: unknown topic")

// Service changes and reads contacts' topic choices.
type Service struct {
	db           *bun.DB
	topics       repository.EmailTopicRepository
	contacts     repository.EmailContactRepository
	suppressions repository.EmailSuppressionRepository
	now          func() time.Time
}

// New builds the service.
func New(db *bun.DB, topics repository.EmailTopicRepository, contacts repository.EmailContactRepository, suppressions repository.EmailSuppressionRepository) *Service {
	return &Service{db: db, topics: topics, contacts: contacts, suppressions: suppressions, now: func() time.Time { return time.Now().UTC() }}
}

// TopicState is one active topic as it stands for a contact. Subscribed is
// false while the contact is unsubscribed from everything.
type TopicState struct {
	Topic      models.EmailTopic
	Subscribed bool
	Choice     models.TopicChoice
}

// Standing is a contact's marketing email as a whole. Unsubscribed is an
// unsubscribe from everything; Blocked is a bounce or complaint, which stops
// all email to the address.
type Standing struct {
	Topics       []TopicState
	Unsubscribed bool
	Blocked      bool
}

// Standing reads the contact's active topics and suppressions.
func (s *Service) Standing(ctx context.Context, c *models.EmailContact) (Standing, error) {
	topics, err := s.topics.List(ctx, false)
	if err != nil {
		return Standing{}, err
	}
	sup, err := s.suppressions.Standing(ctx, c.Email)
	if err != nil {
		return Standing{}, err
	}
	st := Standing{Unsubscribed: sup.Marketing, Blocked: sup.All, Topics: make([]TopicState, 0, len(topics))}
	for i := range topics {
		t := &topics[i]
		st.Topics = append(st.Topics, TopicState{Topic: *t, Subscribed: !sup.Marketing && c.Subscribed(t), Choice: c.Choice(t.Key)})
	}
	return st, nil
}

// Change says who changes a contact's topics. EmailLogID is the email whose
// link made the change, for a link.
type Change struct {
	Source     models.TopicChoiceSource
	By         string
	EmailLogID string
}

// SetTopics turns topics on or off for a contact; topics not in set are
// left alone. Turning a topic on for a contact unsubscribed from everything
// lifts that unsubscribe and records every other active topic as off, so the
// contact gets only what they just chose. An archived topic can be turned off
// but not on. c.Topics is updated to match.
func (s *Service) SetTopics(ctx context.Context, c *models.EmailContact, set map[string]bool, ch Change) error {
	if len(set) == 0 {
		return nil
	}
	all, err := s.topics.List(ctx, true)
	if err != nil {
		return err
	}
	byKey := make(map[string]*models.EmailTopic, len(all))
	for i := range all {
		byKey[all[i].Key] = &all[i]
	}
	turnsOn := false
	for key, on := range set {
		t, ok := byKey[key]
		if !ok || (on && !t.Active()) {
			return fmt.Errorf("%w: %q", ErrUnknownTopic, key)
		}
		turnsOn = turnsOn || on
	}

	at := s.now()
	choice := func(on bool) models.TopicChoice {
		return models.TopicChoice{On: on, Source: ch.Source, At: at, By: ch.By, EmailLogID: ch.EmailLogID}
	}
	choices := make(map[string]models.TopicChoice, len(set))
	for key, on := range set {
		choices[key] = choice(on)
	}
	// Turning a topic on may lift an unsubscribe from everything; the
	// repository decides atomically whether there is one to lift. lift stays
	// non-nil even when every topic is being turned on and it is empty.
	var lift map[string]models.TopicChoice
	if turnsOn {
		lift = map[string]models.TopicChoice{}
		for _, t := range all {
			if _, named := set[t.Key]; !named && t.Active() {
				lift[t.Key] = choice(false)
			}
		}
	}
	lifted, err := s.contacts.ChooseTopics(ctx, c.ID, choices, lift)
	if err != nil {
		return err
	}
	if c.Topics == nil {
		c.Topics = map[string]models.TopicChoice{}
	}
	if lifted {
		maps.Copy(c.Topics, lift)
	}
	maps.Copy(c.Topics, choices)
	return nil
}

// UnsubscribeAll suppresses an address for all marketing email. Its topic
// choices are kept, so a later resubscribe can restore them.
func (s *Service) UnsubscribeAll(ctx context.Context, email string, source models.EmailSuppressionSource) error {
	id, err := models.NewID()
	if err != nil {
		return err
	}
	return s.suppressions.Upsert(ctx, &models.EmailSuppression{
		ID:     id,
		Email:  repository.NormalizeEmail(email),
		Scope:  models.EmailSuppressionScopeMarketing,
		Reason: models.EmailSuppressionReasonUnsubscribe,
		Source: source,
	})
}

// Resubscribe lifts an unsubscribe from everything, leaving topic choices as
// they were.
func (s *Service) Resubscribe(ctx context.Context, email string) error {
	return s.suppressions.RemoveMarketing(ctx, email)
}

// ContactByEmail returns the contact for an address; sql.ErrNoRows when
// there is none.
func (s *Service) ContactByEmail(ctx context.Context, email string) (*models.EmailContact, error) {
	return s.contacts.GetByEmail(ctx, email)
}

// ContactForAccount returns an account's contact.
func (s *Service) ContactForAccount(ctx context.Context, accountID string) (*models.EmailContact, error) {
	return s.contacts.ForAccount(ctx, accountID)
}

// ConfirmContact confirms an imported contact from their confirmation link,
// sent to address, and returns it; sql.ErrNoRows when the contact is gone or
// its address changed since.
func (s *Service) ConfirmContact(ctx context.Context, id, address string) (*models.EmailContact, error) {
	if err := s.contacts.Confirm(ctx, id, address, s.now()); err != nil {
		return nil, err
	}
	return s.contacts.GetByID(ctx, id)
}

// Topic returns one topic, archived or not; sql.ErrNoRows when unknown.
func (s *Service) Topic(ctx context.Context, key string) (*models.EmailTopic, error) {
	return s.topics.Get(ctx, key)
}
