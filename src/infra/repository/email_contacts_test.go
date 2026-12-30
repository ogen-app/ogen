package repository_test

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ogen-app/ogen/src/domain/models"
	"github.com/ogen-app/ogen/src/infra/repository"
	"github.com/ogen-app/ogen/src/pgtest"
)

func TestEmailContactRepository(t *testing.T) {
	db := openMigratedDB(t)
	ctx := t.Context()
	repo := repository.NewEmailContactRepository(db)

	if _, err := db.ExecContext(ctx, `INSERT INTO accounts (id, email, password_hash, name) VALUES ('a1', 'Ann@X.test', 'x', 'Ann')`); err != nil {
		t.Fatal(err)
	}
	// Replica mode skips the trigger, so ForAccount has to create the row.
	c, err := repo.ForAccount(ctx, "a1")
	if err != nil || c.Email != "ann@x.test" || c.Source != models.ContactSourceAccount || !c.Confirmed() {
		t.Fatalf("ForAccount = %+v, %v", c, err)
	}
	again, err := repo.ForAccount(ctx, "a1")
	if err != nil || again.ID != c.ID {
		t.Fatalf("ForAccount twice = %+v, %v", again, err)
	}
	if _, err := repo.ForAccount(ctx, "nope"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown account: %v", err)
	}

	at := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	if _, err := repo.ChooseTopics(ctx, c.ID, map[string]models.TopicChoice{
		models.TopicProductUpdates: {On: false, Source: models.TopicChoiceLink, At: at, EmailLogID: "el1"},
		models.TopicOffersEvents:   {On: true, Source: models.TopicChoiceUser, At: at},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ChooseTopics(ctx, c.ID, map[string]models.TopicChoice{
		models.TopicOffersEvents: {On: false, Source: models.TopicChoiceUser, At: at},
	}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByEmail(ctx, " ANN@x.test")
	if err != nil {
		t.Fatal(err)
	}
	pu, oe := got.Topics[models.TopicProductUpdates], got.Topics[models.TopicOffersEvents]
	if pu.On || pu.EmailLogID != "el1" || !pu.At.Equal(at) || oe.On || len(got.Topics) != 2 {
		t.Fatalf("topics after merges = %+v", got.Topics)
	}
	// Turning every topic on lifts an unsubscribe from everything with an
	// empty lift; a nil lift never does.
	if err := repository.NewEmailSuppressionRepository(db).Upsert(ctx, &models.EmailSuppression{ID: "s-all-on", Email: c.Email, Scope: models.EmailSuppressionScopeMarketing, Reason: models.EmailSuppressionReasonUnsubscribe, Source: models.EmailSuppressionSourceUser}); err != nil {
		t.Fatal(err)
	}
	on := models.TopicChoice{On: true, Source: models.TopicChoiceUser, At: at}
	if lifted, err := repo.ChooseTopics(ctx, c.ID, map[string]models.TopicChoice{models.TopicOffersEvents: on}, nil); err != nil || lifted {
		t.Fatalf("nil lift = %v, %v", lifted, err)
	}
	if lifted, err := repo.ChooseTopics(ctx, c.ID, map[string]models.TopicChoice{models.TopicProductUpdates: on}, map[string]models.TopicChoice{}); err != nil || !lifted {
		t.Fatalf("empty lift = %v, %v", lifted, err)
	}

	if _, err := repo.ChooseTopics(ctx, "nope", map[string]models.TopicChoice{"x": {}}, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("choose on an unknown contact: %v", err)
	}

	// An account whose address another account's contact holds in another
	// case shares that contact.
	if _, err := db.ExecContext(ctx, `INSERT INTO accounts (id, email, password_hash, name) VALUES ('a2', 'ANN@x.test', 'x', 'Ann twin')`); err != nil {
		t.Fatal(err)
	}
	if twin, err := repo.ForAccount(ctx, "a2"); err != nil || twin.ID != c.ID {
		t.Fatalf("case twin = %+v, %v", twin, err)
	}

	supp := repository.NewEmailSuppressionRepository(db)
	for _, scope := range []models.EmailSuppressionScope{models.EmailSuppressionScopeMarketing, models.EmailSuppressionScopeAll} {
		if err := supp.Upsert(ctx, &models.EmailSuppression{ID: "s-" + string(scope), Email: "ANN@x.test", Scope: scope, Reason: models.EmailSuppressionReasonManual, Source: models.EmailSuppressionSourceOps}); err != nil {
			t.Fatal(err)
		}
	}
	st, err := supp.Standing(ctx, "ann@x.test")
	if err != nil || !st.Marketing || !st.All {
		t.Fatalf("standing = %+v, %v", st, err)
	}
	if st, _ = supp.Standing(ctx, "else@x.test"); st.Marketing || st.All {
		t.Fatalf("an unsuppressed address = %+v", st)
	}
}

func TestEmailTopicRepository(t *testing.T) {
	db := openMigratedDB(t)
	ctx := t.Context()
	repo := repository.NewEmailTopicRepository(db)

	topics, err := repo.List(ctx, false)
	if err != nil || len(topics) != 3 || topics[0].Key != models.TopicProductUpdates || topics[2].SubscribeNew {
		t.Fatalf("seeded = %+v, %v", topics, err)
	}
	webinars := &models.EmailTopic{Key: "webinars", Name: "Webinars"}
	if err := repo.Create(ctx, webinars); err != nil || webinars.Position != 4 {
		t.Fatalf("create = %+v, %v", webinars, err)
	}
	webinars.Name, webinars.Position = "Live sessions", 0
	if err := repo.Update(ctx, webinars); err != nil {
		t.Fatal(err)
	}
	if err := repo.Archive(ctx, models.TopicOffersEvents, time.Now()); err != nil {
		t.Fatal(err)
	}
	active, _ := repo.List(ctx, false)
	all, _ := repo.List(ctx, true)
	if len(active) != 3 || active[0].Name != "Live sessions" || len(all) != 4 || all[3].Key != models.TopicOffersEvents {
		t.Fatalf("active = %+v, all = %+v", active, all)
	}
	if err := repo.Update(ctx, &models.EmailTopic{Key: "nope"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("update unknown: %v", err)
	}
}

func TestWeeklyReportOwnerMemberships(t *testing.T) {
	db := openMigratedDB(t)
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO tenants (id, name, slug, tier_id) VALUES ('t-own', 'Owned', 't-own', 'default'), ('t-gone', 'Gone', 't-gone', 'default'), ('t-mem', 'Member', 't-mem', 'default')`,
		`UPDATE tenants SET status = 'deleted', deleted_at = now() WHERE id = 't-gone'`,
		`INSERT INTO users (id, name, email, tenant_id, account_id, role, weekly_report_opt_out) VALUES
			('u-own', 'A', 'a@x.test', 't-own', 'acc', 'owner', TRUE),
			('u-gone', 'A', 'a@x.test', 't-gone', 'acc', 'owner', FALSE),
			('u-mem', 'A', 'a@x.test', 't-mem', 'acc', 'member', FALSE)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	got, err := repository.NewWeeklyReportRepository(db).OwnerMemberships(ctx, "acc")
	if err != nil || len(got) != 1 || got[0].UserID != "u-own" || got[0].TenantName != "Owned" || !got[0].OptedOut {
		t.Fatalf("owner memberships = %+v, %v", got, err)
	}
}

// TestChooseTopicsLiftsOnce turns two different topics on at once for a
// contact unsubscribed from everything: exactly one call lifts the
// unsubscribe, and both choices stand.
func TestChooseTopicsLiftsOnce(t *testing.T) {
	db := pgtest.MustDB()
	t.Cleanup(func() { _ = db.Close() })
	ctx := t.Context()
	repo := repository.NewEmailContactRepository(db)
	supp := repository.NewEmailSuppressionRepository(db)

	for round := range 5 {
		id := fmt.Sprintf("c%d", round)
		addr := id + "@x.test"
		if _, err := db.ExecContext(ctx, `INSERT INTO email_contacts (id, email, source, confirmed_at) VALUES (?, ?, 'import', now())`, id, addr); err != nil {
			t.Fatal(err)
		}
		if err := supp.Upsert(ctx, &models.EmailSuppression{ID: "s" + id, Email: addr, Scope: models.EmailSuppressionScopeMarketing, Reason: models.EmailSuppressionReasonUnsubscribe, Source: models.EmailSuppressionSourceUser}); err != nil {
			t.Fatal(err)
		}
		on := models.TopicChoice{On: true, Source: models.TopicChoiceUser}
		off := models.TopicChoice{On: false, Source: models.TopicChoiceUser}
		calls := []struct{ choose, lift map[string]models.TopicChoice }{
			{map[string]models.TopicChoice{models.TopicProductUpdates: on}, map[string]models.TopicChoice{models.TopicTipsOnboarding: off, models.TopicOffersEvents: off}},
			{map[string]models.TopicChoice{models.TopicOffersEvents: on}, map[string]models.TopicChoice{models.TopicTipsOnboarding: off, models.TopicProductUpdates: off}},
		}
		var wg sync.WaitGroup
		lifts := make([]bool, len(calls))
		errs := make([]error, len(calls))
		for i, call := range calls {
			wg.Go(func() { lifts[i], errs[i] = repo.ChooseTopics(ctx, id, call.choose, call.lift) })
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || lifts[0] == lifts[1] {
			t.Fatalf("round %d: lifts %v, errs %v", round, lifts, errs)
		}
		c, err := repo.GetByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !c.Topics[models.TopicProductUpdates].On || !c.Topics[models.TopicOffersEvents].On || c.Topics[models.TopicTipsOnboarding].On {
			t.Fatalf("round %d: topics %+v", round, c.Topics)
		}
		if st, _ := supp.Standing(ctx, addr); st.Marketing {
			t.Fatalf("round %d: still unsubscribed", round)
		}
	}
}
