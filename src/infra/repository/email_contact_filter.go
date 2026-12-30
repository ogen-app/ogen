package repository

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
)

// ErrInvalidCondition is a contact filter or segment rule with an unknown
// field or operator, or values that don't fit them.
var ErrInvalidCondition = errors.New("invalid condition")

// Contact statuses, as the contacts list shows them.
const (
	ContactStatusSubscribed    = "subscribed"
	ContactStatusSomeTopicsOff = "some_topics_off"
	ContactStatusUnsubscribed  = "unsubscribed"
	ContactStatusPending       = "pending"
	ContactStatusBlocked       = "blocked"
)

var contactStatuses = []string{ContactStatusSubscribed, ContactStatusSomeTopicsOff, ContactStatusUnsubscribed, ContactStatusPending, ContactStatusBlocked}

// The SQL below reads email_contacts as ec.

// topicOnSQL is whether the contact's own choice lets topic t through: its
// choice, or the topic's default.
const topicOnSQL = `COALESCE((ec.topics -> t.key ->> 'on')::boolean, t.subscribe_new)`

// reachableSQL is a contact marketing email can reach at all: confirmed, and
// the address isn't suppressed.
const reachableSQL = `(ec.confirmed_at IS NOT NULL AND NOT EXISTS (SELECT 1 FROM email_suppressions s WHERE s.email = ec.email))`

// contactStatusSQL classifies a contact, worst first: a bounce or complaint,
// an unsubscribe from everything, an import still to confirm, every topic
// off, some topic turned off, or subscribed.
const contactStatusSQL = `CASE
	WHEN EXISTS (SELECT 1 FROM email_suppressions s WHERE s.email = ec.email AND s.scope = 'all') THEN 'blocked'
	WHEN EXISTS (SELECT 1 FROM email_suppressions s WHERE s.email = ec.email AND s.scope = 'marketing') THEN 'unsubscribed'
	WHEN ec.confirmed_at IS NULL THEN 'pending'
	WHEN NOT EXISTS (SELECT 1 FROM email_topics t WHERE t.archived_at IS NULL AND ` + topicOnSQL + `) THEN 'unsubscribed'
	WHEN EXISTS (SELECT 1 FROM email_topics t WHERE t.archived_at IS NULL AND (ec.topics -> t.key ->> 'on') = 'false') THEN 'some_topics_off'
	ELSE 'subscribed' END`

// lastActiveSQL is the account's latest known-device sighting.
const lastActiveSQL = `(SELECT max(d.last_seen_at) FROM account_known_devices d WHERE d.account_id = ec.account_id)`

// lastOpenedSQL is the latest first open among the contact's logged emails.
const lastOpenedSQL = `(SELECT max(l.first_opened_at) FROM email_logs l WHERE l.contact_id = ec.id)`

// billingStatusSQL approximates the operator tenant list's billing status
// for workspace tn: complimentary, the status of its newest live
// subscription, or awaiting_checkout / not_required.
const billingStatusSQL = `CASE WHEN tn.complimentary THEN 'complimentary' ELSE COALESCE(
	(SELECT bs.status FROM billing_subscriptions bs WHERE bs.tenant_id = tn.id AND bs.invalidated_at IS NULL ORDER BY bs.created_at DESC LIMIT 1),
	CASE WHEN tn.billing_required THEN 'awaiting_checkout' ELSE 'not_required' END) END`

// listMemberSQL is whether the contact is in list a: a static member, or, for
// a list synced from a group, an account in one of the group's workspaces.
const listMemberSQL = `((a.group_id IS NULL AND EXISTS (SELECT 1 FROM email_audience_members m WHERE m.audience_id = a.id AND m.contact_id = ec.id))
	OR (a.group_id IS NOT NULL AND EXISTS (SELECT 1 FROM users u JOIN tenants tn ON tn.id = u.tenant_id
		JOIN tenant_group_assignments g ON g.tenant_id = u.tenant_id
		WHERE u.account_id = ec.account_id AND tn.deleted_at IS NULL AND g.group_id = a.group_id)))`

// inMembership is whether one of the contact's workspaces (u joined to tn)
// meets pred. Deleted workspaces count only when includeDeleted.
func inMembership(pred string, includeDeleted bool) string {
	live := " AND tn.deleted_at IS NULL"
	if includeDeleted {
		live = ""
	}
	return `EXISTS (SELECT 1 FROM users u JOIN tenants tn ON tn.id = u.tenant_id WHERE u.account_id = ec.account_id` + live + ` AND ` + pred + `)`
}

// sqlPart is a WHERE fragment with its bun "?" arguments.
type sqlPart struct {
	sql  string
	args []any
}

// setField builds "the contact matches any of values" for a field compared
// by membership in a set.
type setField func(values []string) sqlPart

// setFields are the fields with "is" / "is_not". filterOnly marks the ones a
// segment can't use.
var setFields = map[string]struct {
	build      setField
	filterOnly bool
}{
	"tier": {build: func(v []string) sqlPart {
		return sqlPart{inMembership(`tn.tier_id IN (?)`, false), []any{bun.List(v)}}
	}},
	"group": {build: func(v []string) sqlPart {
		return sqlPart{inMembership(`EXISTS (SELECT 1 FROM tenant_group_assignments g WHERE g.tenant_id = u.tenant_id AND g.group_id IN (?))`, false), []any{bun.List(v)}}
	}},
	"role": {build: func(v []string) sqlPart {
		return sqlPart{inMembership(`u.role IN (?)`, false), []any{bun.List(v)}}
	}},
	"workspace_status": {build: func(v []string) sqlPart {
		return sqlPart{inMembership(`tn.status IN (?)`, true), []any{bun.List(v)}}
	}},
	"billing_status": {build: func(v []string) sqlPart {
		return sqlPart{inMembership(billingStatusSQL+` IN (?)`, false), []any{bun.List(v)}}
	}},
	"source": {build: func(v []string) sqlPart {
		return sqlPart{`ec.source IN (?)`, []any{bun.List(v)}}
	}},
	"list": {build: func(v []string) sqlPart {
		return sqlPart{`EXISTS (SELECT 1 FROM email_audiences a WHERE a.id IN (?) AND a.kind = 'list' AND ` + listMemberSQL + `)`, []any{bun.List(v)}}
	}},
	"status": {filterOnly: true, build: func(v []string) sqlPart {
		return sqlPart{`(` + contactStatusSQL + `) IN (?)`, []any{bun.List(v)}}
	}},
	"topic": {filterOnly: true, build: func(v []string) sqlPart {
		return sqlPart{`(` + reachableSQL + ` AND EXISTS (SELECT 1 FROM email_topics t WHERE t.key IN (?) AND t.archived_at IS NULL AND ` + topicOnSQL + `))`, []any{bun.List(v)}}
	}},
}

// dateFields are the fields with date operators; never says whether "never"
// applies.
var dateFields = map[string]struct {
	expr       string
	never      bool
	filterOnly bool
}{
	"added":       {expr: `ec.created_at`},
	"last_active": {expr: lastActiveSQL, never: true},
	"last_opened": {expr: lastOpenedSQL, never: true, filterOnly: true},
}

// compileConditions turns conditions into one WHERE fragment, ANDed or, with
// matchAny, ORed. segment rejects the filter-only fields. No conditions match
// every contact.
func compileConditions(conds []models.AudienceCondition, matchAny, segment bool) (sqlPart, error) {
	if len(conds) == 0 {
		return sqlPart{sql: "TRUE"}, nil
	}
	parts := make([]string, 0, len(conds))
	var args []any
	for _, c := range conds {
		p, err := compileCondition(c, segment)
		if err != nil {
			return sqlPart{}, err
		}
		parts = append(parts, "("+p.sql+")")
		args = append(args, p.args...)
	}
	join := " AND "
	if matchAny {
		join = " OR "
	}
	return sqlPart{"(" + strings.Join(parts, join) + ")", args}, nil
}

func compileCondition(c models.AudienceCondition, segment bool) (sqlPart, error) {
	if f, ok := setFields[c.Field]; ok && (!segment || !f.filterOnly) {
		return compileSet(c, f.build)
	}
	if f, ok := dateFields[c.Field]; ok && (!segment || !f.filterOnly) {
		return compileDate(c, f.expr, f.never)
	}
	return sqlPart{}, fmt.Errorf("%w: unknown field %q", ErrInvalidCondition, c.Field)
}

func compileSet(c models.AudienceCondition, build setField) (sqlPart, error) {
	values := slices.DeleteFunc(slices.Clone(c.Values), func(v string) bool { return strings.TrimSpace(v) == "" })
	if len(values) == 0 {
		return sqlPart{}, fmt.Errorf("%w: %s needs a value", ErrInvalidCondition, c.Field)
	}
	if c.Field == "status" {
		for _, v := range values {
			if !slices.Contains(contactStatuses, v) {
				return sqlPart{}, fmt.Errorf("%w: unknown status %q", ErrInvalidCondition, v)
			}
		}
	}
	p := build(values)
	switch c.Op {
	case "is":
		return p, nil
	case "is_not":
		return sqlPart{"NOT " + p.sql, p.args}, nil
	}
	return sqlPart{}, fmt.Errorf("%w: %s takes is or is_not, not %q", ErrInvalidCondition, c.Field, c.Op)
}

func compileDate(c models.AudienceCondition, expr string, never bool) (sqlPart, error) {
	switch c.Op {
	case "after", "before":
		at, err := conditionDate(c)
		if err != nil {
			return sqlPart{}, err
		}
		cmp := " > ?"
		if c.Op == "before" {
			cmp = " < ?"
		}
		return sqlPart{expr + cmp, []any{at}}, nil
	case "within_days", "more_than_days_ago":
		days, err := conditionDays(c)
		if err != nil {
			return sqlPart{}, err
		}
		if c.Op == "within_days" {
			return sqlPart{expr + ` >= now() - make_interval(days => ?)`, []any{days}}, nil
		}
		return sqlPart{`(` + expr + ` IS NULL OR ` + expr + ` < now() - make_interval(days => ?))`, []any{days}}, nil
	case "never":
		if never {
			return sqlPart{sql: expr + ` IS NULL`}, nil
		}
	}
	return sqlPart{}, fmt.Errorf("%w: %s can't take %q", ErrInvalidCondition, c.Field, c.Op)
}

func conditionDate(c models.AudienceCondition) (time.Time, error) {
	if len(c.Values) == 1 {
		v := strings.TrimSpace(c.Values[0])
		if at, err := time.Parse(time.DateOnly, v); err == nil {
			return at, nil
		}
		if at, err := time.Parse(time.RFC3339, v); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("%w: %s %s needs one date (YYYY-MM-DD or RFC 3339)", ErrInvalidCondition, c.Field, c.Op)
}

// maxConditionDays bounds a day count to ten years.
const maxConditionDays = 3650

func conditionDays(c models.AudienceCondition) (int, error) {
	if len(c.Values) == 1 {
		if n, err := strconv.Atoi(strings.TrimSpace(c.Values[0])); err == nil && n > 0 && n <= maxConditionDays {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%w: %s %s needs a day count from 1 to %d", ErrInvalidCondition, c.Field, c.Op, maxConditionDays)
}

// ValidateRules checks a segment's rules compile.
func ValidateRules(r *models.AudienceRules) error {
	if r == nil {
		return fmt.Errorf("%w: a segment needs rules", ErrInvalidCondition)
	}
	if r.Match != "" && r.Match != "all" && r.Match != "any" {
		return fmt.Errorf("%w: match is all or any", ErrInvalidCondition)
	}
	_, err := compileConditions(r.Conditions, r.MatchAny(), true)
	return err
}
