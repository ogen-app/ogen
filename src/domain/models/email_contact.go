package models

import (
	"time"

	"github.com/uptrace/bun"
)

// The seeded email topics. Operators add more from Harbor.
const (
	TopicProductUpdates = "product_updates"
	TopicTipsOnboarding = "tips_onboarding"
	TopicOffersEvents   = "offers_events"
)

// EmailTopic is a kind of marketing email a contact can turn on or off.
// SubscribeNew is whether a contact who never chose is subscribed; it is
// fixed once the topic exists. An archived topic is off for everyone.
type EmailTopic struct {
	bun.BaseModel `bun:"table:email_topics,alias:etp" swaggerignore:"true"`

	Key          string     `bun:"key,pk"                                       json:"key"`
	Name         string     `bun:"name,notnull"                                 json:"name"`
	Description  string     `bun:"description,notnull"                          json:"description"`
	SubscribeNew bool       `bun:"subscribe_new,notnull"                        json:"subscribe_new"`
	Position     int        `bun:"position,notnull"                             json:"position"`
	CreatedAt    time.Time  `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	ArchivedAt   *time.Time `bun:"archived_at"                                  json:"archived_at,omitempty"`
}

// Active reports whether the topic can be sent and chosen.
func (t *EmailTopic) Active() bool { return t.ArchivedAt == nil }

// EmailContactSource is how a contact came to be.
type EmailContactSource string

const (
	ContactSourceAccount EmailContactSource = "account"
	ContactSourceImport  EmailContactSource = "import"
	ContactSourceManual  EmailContactSource = "manual"
)

// TopicChoiceSource is who or what made a topic choice.
type TopicChoiceSource string

const (
	// TopicChoiceDefault is no choice: the topic's SubscribeNew applies.
	TopicChoiceDefault  TopicChoiceSource = "default"
	TopicChoiceUser     TopicChoiceSource = "user"
	TopicChoiceLink     TopicChoiceSource = "link"
	TopicChoiceOperator TopicChoiceSource = "operator"
	TopicChoiceImport   TopicChoiceSource = "import"
)

// TopicChoice is a contact's choice for one topic. EmailLogID is the email
// whose link made it, so a broadcast's report can count its unsubscribes.
type TopicChoice struct {
	On         bool              `json:"on"`
	Source     TopicChoiceSource `json:"source"`
	At         time.Time         `json:"at"`
	By         string            `json:"by,omitempty"`
	EmailLogID string            `json:"email_log_id,omitempty"`
}

// EmailConsent records how an imported contact agreed to be emailed.
type EmailConsent struct {
	Method    string    `json:"method"`
	Statement string    `json:"statement"`
	At        time.Time `json:"at"`
	By        string    `json:"by"`
}

// EmailContact is one address marketing email can go to. Every account has
// one, kept in step with the account by a trigger; imports add contacts with
// no account. Email is normalised (see repository.NormalizeEmail).
// ConfirmedAt is nil for an import waiting for its confirmation click.
type EmailContact struct {
	bun.BaseModel `bun:"table:email_contacts,alias:ec" swaggerignore:"true"`

	ID          string                 `bun:"id,pk"                                        json:"id"`
	Email       string                 `bun:"email,notnull"                                json:"email"`
	AccountID   string                 `bun:"account_id,nullzero"                          json:"account_id,omitempty"`
	Name        string                 `bun:"name,notnull"                                 json:"name"`
	Source      EmailContactSource     `bun:"source,notnull"                               json:"source"`
	Consent     *EmailConsent          `bun:"consent,type:jsonb"                           json:"consent,omitempty"`
	ConfirmedAt *time.Time             `bun:"confirmed_at"                                 json:"confirmed_at,omitempty"`
	Topics      map[string]TopicChoice `bun:"topics,type:jsonb,notnull"                    json:"topics"`
	CreatedAt   time.Time              `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt   time.Time              `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// Subscribed reports whether the contact's own choice lets topic through:
// its choice when it made one, the topic's default otherwise. Suppressions
// and confirmation are checked separately.
func (c *EmailContact) Subscribed(topic *EmailTopic) bool {
	if !topic.Active() {
		return false
	}
	if ch, ok := c.Topics[topic.Key]; ok {
		return ch.On
	}
	return topic.SubscribeNew
}

// Choice returns the contact's choice for key, with source default when it
// made none.
func (c *EmailContact) Choice(key string) TopicChoice {
	if ch, ok := c.Topics[key]; ok {
		return ch
	}
	return TopicChoice{Source: TopicChoiceDefault}
}

// Confirmed reports whether the contact may get marketing email.
func (c *EmailContact) Confirmed() bool { return c.ConfirmedAt != nil }

// DefaultContactFor is the contact an address has before any row exists for
// it: confirmed, with no choices, so every topic's default applies.
func DefaultContactFor(email string) *EmailContact {
	now := time.Now().UTC()
	return &EmailContact{Email: email, Source: ContactSourceAccount, ConfirmedAt: &now, Topics: map[string]TopicChoice{}}
}
