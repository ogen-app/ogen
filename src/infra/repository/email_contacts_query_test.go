package repository_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"testing"

	"github.com/uptrace/bun"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
)

// seedAudience is a small world for the contact filters:
//
//	c-ann  account a-ann, owner of t-pro (tier t-gold, group beta, active,
//	       complimentary); seen 2 days ago; opened an email 3 days ago;
//	       turned Tips off
//	c-bob  account a-bob, member of t-sus (default tier, suspended); seen 40
//	       days ago; unsubscribed from everything
//	c-cat  account a-cat, owner of t-pay (default tier, billing required,
//	       subscription past_due); never seen; bounced
//	c-imp  import, confirmed, in list l-static, Offers on
//	c-pen  import, pending
func seedAudience(t *testing.T, db *bun.DB) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO tenant_tiers (id, name) VALUES ('t-gold', 'Gold test tier')`,
		`INSERT INTO tenant_groups (id, name) VALUES ('beta', 'Beta')`,
		`INSERT INTO tenants (id, name, slug, tier_id, status, complimentary) VALUES ('t-pro', 'Pro Co', 't-pro', 't-gold', 'active', TRUE)`,
		`INSERT INTO tenants (id, name, slug, tier_id, status) VALUES ('t-sus', 'Sus Co', 't-sus', 'default', 'suspended')`,
		`INSERT INTO tenants (id, name, slug, tier_id, status, billing_required) VALUES ('t-pay', 'Pay Co', 't-pay', 'default', 'active', TRUE)`,
		`INSERT INTO tenant_group_assignments (tenant_id, group_id) VALUES ('t-pro', 'beta')`,
		`INSERT INTO billing_subscriptions (id, tenant_id, provider, provider_subscription_id, status, test_mode, provider_updated_at)
			VALUES ('bs1', 't-pay', 'polar', 'ps1', 'past_due', FALSE, now())`,
		`INSERT INTO accounts (id, email, password_hash, name) VALUES ('a-ann', 'ann@x.test', 'x', 'Ann'), ('a-bob', 'bob@x.test', 'x', 'Bob'), ('a-cat', 'cat@x.test', 'x', 'Cat')`,
		`INSERT INTO users (id, name, email, tenant_id, account_id, role) VALUES
			('u-ann', 'Ann', 'ann@x.test', 't-pro', 'a-ann', 'owner'),
			('u-bob', 'Bob', 'bob@x.test', 't-sus', 'a-bob', 'member'),
			('u-cat', 'Cat', 'cat@x.test', 't-pay', 'a-cat', 'owner')`,
		`INSERT INTO email_contacts (id, email, account_id, name, source, confirmed_at, topics, created_at) VALUES
			('c-ann', 'ann@x.test', 'a-ann', 'Ann', 'account', now(), '{"tips_onboarding":{"on":false,"source":"user"}}', now() - interval '50 days'),
			('c-bob', 'bob@x.test', 'a-bob', 'Bob', 'account', now(), '{}', now() - interval '40 days'),
			('c-cat', 'cat@x.test', 'a-cat', 'Cat', 'account', now(), '{}', now() - interval '30 days')`,
		`INSERT INTO email_contacts (id, email, name, source, confirmed_at, topics, created_at) VALUES
			('c-imp', 'imp@x.test', 'Imp', 'import', now(), '{"offers_events":{"on":true,"source":"import"}}', now() - interval '5 days'),
			('c-pen', 'pen@x.test', '', 'import', NULL, '{}', now() - interval '1 day')`,
		`INSERT INTO account_known_devices (id, account_id, device_hash, last_seen_at) VALUES
			('d1', 'a-ann', 'h1', now() - interval '2 days'), ('d2', 'a-bob', 'h2', now() - interval '40 days')`,
		`INSERT INTO email_logs (id, template_id, kind, to_email, status, contact_id, first_opened_at) VALUES
			('l1', 'drip_day2', 'marketing', 'ann@x.test', 'opened', 'c-ann', now() - interval '3 days')`,
		`INSERT INTO email_suppressions (id, email, scope, reason, source) VALUES
			('s1', 'bob@x.test', 'marketing', 'unsubscribe', 'user'), ('s2', 'cat@x.test', 'all', 'bounce', 'webhook')`,
		`INSERT INTO email_audiences (id, name, kind) VALUES ('l-static', 'Static', 'list')`,
		`INSERT INTO email_audiences (id, name, kind, group_id) VALUES ('l-beta', 'Beta', 'list', 'beta')`,
		`INSERT INTO email_audiences (id, name, kind, rules) VALUES ('s-owners', 'Owners', 'segment', '{"match":"all","conditions":[{"field":"role","op":"is","values":["owner"]}]}')`,
		`INSERT INTO email_audience_members (audience_id, contact_id) VALUES ('l-static', 'c-imp')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func cond(field, op string, values ...string) models.AudienceCondition {
	return models.AudienceCondition{Field: field, Op: op, Values: values}
}

func listIDs(t *testing.T, repo repository.EmailContactRepository, q repository.ContactQuery) []string {
	t.Helper()
	rows, err := repo.List(context.Background(), q)
	if err != nil {
		t.Fatalf("list %+v: %v", q, err)
	}
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	slices.Sort(ids)
	return ids
}

func TestContactFilters(t *testing.T) {
	db := openMigratedDB(t)
	seedAudience(t, db)
	repo := repository.NewEmailContactRepository(db)

	cases := []struct {
		name string
		cond models.AudienceCondition
		want []string
	}{
		{"tier", cond("tier", "is", "t-gold"), []string{"c-ann"}},
		{"tier is_not", cond("tier", "is_not", "t-gold"), []string{"c-bob", "c-cat", "c-imp", "c-pen"}},
		{"group", cond("group", "is", "beta"), []string{"c-ann"}},
		{"role", cond("role", "is", "owner"), []string{"c-ann", "c-cat"}},
		{"workspace_status", cond("workspace_status", "is", "suspended"), []string{"c-bob"}},
		{"billing complimentary", cond("billing_status", "is", "complimentary"), []string{"c-ann"}},
		{"billing past_due", cond("billing_status", "is", "past_due"), []string{"c-cat"}},
		{"billing not_required", cond("billing_status", "is", "not_required"), []string{"c-bob"}},
		{"source", cond("source", "is", "import"), []string{"c-imp", "c-pen"}},
		{"static list", cond("list", "is", "l-static"), []string{"c-imp"}},
		{"synced list", cond("list", "is", "l-beta"), []string{"c-ann"}},
		{"added within", cond("added", "within_days", "10"), []string{"c-imp", "c-pen"}},
		{"added before", cond("added", "more_than_days_ago", "35"), []string{"c-ann", "c-bob"}},
		{"last_active within", cond("last_active", "within_days", "7"), []string{"c-ann"}},
		{"last_active older", cond("last_active", "more_than_days_ago", "30"), []string{"c-bob", "c-cat", "c-imp", "c-pen"}},
		{"last_active never", cond("last_active", "never"), []string{"c-cat", "c-imp", "c-pen"}},
		{"last_opened within", cond("last_opened", "within_days", "7"), []string{"c-ann"}},
		{"status subscribed", cond("status", "is", "subscribed"), []string{"c-imp"}},
		{"status some off", cond("status", "is", "some_topics_off"), []string{"c-ann"}},
		{"status unsubscribed", cond("status", "is", "unsubscribed"), []string{"c-bob"}},
		{"status blocked", cond("status", "is", "blocked"), []string{"c-cat"}},
		{"status pending", cond("status", "is", "pending"), []string{"c-pen"}},
		{"topic", cond("topic", "is", "offers_events"), []string{"c-imp"}},
		{"topic tips", cond("topic", "is", "tips_onboarding"), []string{"c-imp"}},
		{"topic is_not", cond("topic", "is_not", "product_updates"), []string{"c-bob", "c-cat", "c-pen"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := listIDs(t, repo, repository.ContactQuery{Conditions: []models.AudienceCondition{tc.cond}})
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}

	if got := listIDs(t, repo, repository.ContactQuery{Query: "IMP"}); !slices.Equal(got, []string{"c-imp"}) {
		t.Errorf("query: %v", got)
	}
	matchAny := &models.AudienceRules{Match: "any", Conditions: []models.AudienceCondition{cond("tier", "is", "t-gold"), cond("source", "is", "import")}}
	if got := listIDs(t, repo, repository.ContactQuery{Rules: matchAny}); !slices.Equal(got, []string{"c-ann", "c-imp", "c-pen"}) {
		t.Errorf("match any: %v", got)
	}
	if got := listIDs(t, repo, repository.ContactQuery{AudienceID: "s-owners"}); !slices.Equal(got, []string{"c-ann", "c-cat"}) {
		t.Errorf("segment members: %v", got)
	}
	if _, err := repo.List(t.Context(), repository.ContactQuery{AudienceID: "nope"}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("unknown audience: %v", err)
	}

	// A segment can't use the filter-only fields, and junk is refused.
	for _, bad := range []*models.AudienceRules{
		{Conditions: []models.AudienceCondition{cond("status", "is", "subscribed")}},
		{Conditions: []models.AudienceCondition{cond("topic", "is", "offers_events")}},
		{Conditions: []models.AudienceCondition{cond("tier", "contains", "pro")}},
		{Conditions: []models.AudienceCondition{cond("added", "within_days", "soon")}},
		{Conditions: []models.AudienceCondition{cond("added", "never")}},
		{Conditions: []models.AudienceCondition{cond("tier", "is")}},
		{Match: "most"},
	} {
		if err := repository.ValidateRules(bad); !errors.Is(err, repository.ErrInvalidCondition) {
			t.Errorf("rules %+v: %v", bad, err)
		}
	}
	if _, err := repo.List(t.Context(), repository.ContactQuery{Conditions: []models.AudienceCondition{cond("status", "is", "happy")}}); !errors.Is(err, repository.ErrInvalidCondition) {
		t.Errorf("unknown status: %v", err)
	}
}

func TestContactCountsAndRows(t *testing.T) {
	db := openMigratedDB(t)
	seedAudience(t, db)
	repo := repository.NewEmailContactRepository(db)
	ctx := t.Context()

	counts, err := repo.Count(ctx, repository.ContactQuery{})
	if err != nil {
		t.Fatal(err)
	}
	// Reach leaves out the unsubscribed, the bounced and the pending: Ann
	// (Tips off) and Imp remain.
	want := map[string]int{models.TopicProductUpdates: 2, models.TopicTipsOnboarding: 1, models.TopicOffersEvents: 1}
	if counts.Total != 5 || counts.Workspaces != 3 || len(counts.Reach) != 3 {
		t.Fatalf("counts = %+v", counts)
	}
	for k, n := range want {
		if counts.Reach[k] != n {
			t.Errorf("reach %s = %d, want %d", k, counts.Reach[k], n)
		}
	}
	owners, err := repo.Count(ctx, repository.ContactQuery{AudienceID: "s-owners"})
	if err != nil || owners.Total != 2 || owners.Workspaces != 2 || owners.Reach[models.TopicProductUpdates] != 1 {
		t.Fatalf("owners = %+v, %v", owners, err)
	}

	// Paging, newest first.
	page, err := repo.List(ctx, repository.ContactQuery{Limit: 2})
	if err != nil || len(page) != 2 || page[0].ID != "c-pen" || page[1].ID != "c-imp" {
		t.Fatalf("page 1 = %+v, %v", page, err)
	}
	next, err := repo.List(ctx, repository.ContactQuery{Limit: 2, CursorCreatedAt: page[1].CreatedAt, CursorID: page[1].ID})
	if err != nil || len(next) != 2 || next[0].ID != "c-cat" {
		t.Fatalf("page 2 = %+v, %v", next, err)
	}

	row, err := repo.GetRow(ctx, "c-ann")
	if err != nil || row.Status != repository.ContactStatusSomeTopicsOff || row.LastActiveAt == nil || row.LastOpenedAt == nil {
		t.Fatalf("row = %+v, %v", row, err)
	}
	if _, err := repo.GetRow(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown row: %v", err)
	}
	ws, err := repo.Workspaces(ctx, []string{"a-ann", "a-bob"})
	if err != nil || len(ws["a-ann"]) != 1 || ws["a-ann"][0].TierName != "Gold test tier" || ws["a-bob"][0].WorkspaceStatus != "suspended" {
		t.Fatalf("workspaces = %+v, %v", ws, err)
	}
}

func TestEmailAudienceRepository(t *testing.T) {
	db := openMigratedDB(t)
	seedAudience(t, db)
	repo := repository.NewEmailAudienceRepository(db)
	ctx := t.Context()

	added, err := repo.AddMembers(ctx, db, "l-static", []string{"c-imp", "c-ann", "nope"}, "op@ogen.test")
	if err != nil || added != 1 {
		t.Fatalf("add = %d, %v", added, err)
	}
	lists, err := repo.ListsFor(ctx, "c-ann")
	if err != nil || len(lists) != 2 {
		t.Fatalf("Ann's lists = %+v, %v", lists, err)
	}
	removed, err := repo.RemoveMembers(ctx, "l-static", []string{"c-ann", "c-pen"})
	if err != nil || removed != 1 {
		t.Fatalf("remove = %d, %v", removed, err)
	}
	segs, err := repo.List(ctx, models.AudienceSegment)
	if err != nil || len(segs) != 1 || segs[0].Rules == nil || segs[0].Rules.Conditions[0].Field != "role" {
		t.Fatalf("segments = %+v, %v", segs, err)
	}
	seg := &segs[0]
	seg.Name = "All owners"
	seg.Rules.Match = "any"
	if err := repo.Update(ctx, seg); err != nil || seg.Kind != models.AudienceSegment {
		t.Fatalf("update = %+v, %v", seg, err)
	}
	if err := repo.Delete(ctx, "l-static"); err != nil {
		t.Fatal(err)
	}
	if err := repo.Delete(ctx, "l-static"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("delete twice: %v", err)
	}
}
