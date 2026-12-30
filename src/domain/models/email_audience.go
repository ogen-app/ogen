package models

import (
	"time"

	"github.com/uptrace/bun"
)

// EmailAudienceKind is a list (static, or synced from a tenant group) or a
// segment (defined by rules).
type EmailAudienceKind string

const (
	AudienceList    EmailAudienceKind = "list"
	AudienceSegment EmailAudienceKind = "segment"
)

// AudienceCondition is one segment rule or contact filter: a field, an
// operator and its values. The fields and operators are listed in the
// email.v1 Condition message.
type AudienceCondition struct {
	Field  string   `json:"field"`
	Op     string   `json:"op"`
	Values []string `json:"values"`
}

// AudienceRules is a segment's definition. Match is "all" or "any".
type AudienceRules struct {
	Match      string              `json:"match"`
	Conditions []AudienceCondition `json:"conditions"`
}

// MatchAny reports whether a contact needs to meet only one condition.
func (r *AudienceRules) MatchAny() bool { return r.Match == "any" }

// EmailAudience is a named group of contacts a broadcast can go to. A list
// with a GroupID is synced: its members are the contacts whose accounts
// belong to the group's workspaces, worked out when read. A segment's
// members are the contacts its Rules match, also worked out when read.
type EmailAudience struct {
	bun.BaseModel `bun:"table:email_audiences,alias:ea" swaggerignore:"true"`

	ID        string            `bun:"id,pk"                                        json:"id"`
	Name      string            `bun:"name,notnull"                                 json:"name"`
	Kind      EmailAudienceKind `bun:"kind,notnull"                                 json:"kind"`
	Rules     *AudienceRules    `bun:"rules,type:jsonb"                             json:"rules,omitempty"`
	GroupID   string            `bun:"group_id,nullzero"                            json:"group_id,omitempty"`
	CreatedBy string            `bun:"created_by,notnull"                           json:"created_by"`
	CreatedAt time.Time         `bun:"created_at,notnull,default:current_timestamp" json:"created_at"`
	UpdatedAt time.Time         `bun:"updated_at,notnull,default:current_timestamp" json:"updated_at"`
}

// Static reports whether members are added and removed by hand.
func (a *EmailAudience) Static() bool { return a.Kind == AudienceList && a.GroupID == "" }
