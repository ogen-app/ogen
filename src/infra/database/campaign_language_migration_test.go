package database

import (
	"os"
	"strings"
	"testing"

	"github.com/ogen-app/ogen/src/domain/language"
)

const (
	campaignLanguageUp = "migrations/20261214100000_campaign_language_normalize.up.sql"
	postLanguageUp     = "migrations/20261214100001_post_language.up.sql"
	postLanguageDown   = "migrations/20261214100001_post_language.down.sql"
)

// TestCampaignLanguageAliasesCoverCatalog keeps the migration's alias table in
// step with the language catalog: every code, English name and native name
// (with and without accents) maps to its code.
func TestCampaignLanguageAliasesCoverCatalog(t *testing.T) {
	sql, err := os.ReadFile(campaignLanguageUp)
	if err != nil {
		t.Fatal(err)
	}
	body := string(sql)
	for _, l := range language.All() {
		for _, alias := range []string{l.Code, strings.ToLower(l.Name), strings.ToLower(l.NativeName), language.Fold(l.NativeName)} {
			if row := "('" + alias + "', '" + l.Code + "')"; !strings.Contains(body, row) {
				t.Errorf("alias table lacks %s", row)
			}
		}
	}
}

// TestCampaignLanguageMigrations re-applies both migrations over typed
// languages and checks each becomes a catalog code or empty, and that posts take
// their campaign's language.
func TestCampaignLanguageMigrations(t *testing.T) {
	ctx := t.Context()
	db, m := throwawayDB(t, "campaign_language")
	if _, err := m.Migrate(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	q := newMigrationSQL(t, db)
	q.execFile(postLanguageDown)

	q.exec(`INSERT INTO accounts (id, email, password_hash, name) VALUES ('acc', 'o@x.test', 'x', 'Owner')`)
	q.exec(`INSERT INTO users (id, name, email, tenant_id, account_id) VALUES ('u', 'Owner', 'o@x.test', 'default', 'acc')`)
	q.exec(`INSERT INTO campaigns (id, name, campaign_type_id, created_by, tenant_id, language) VALUES
		('c1', 'Code', 'uw', 'u', 'default', 'DE'),
		('c2', 'Region', 'uw', 'u', 'default', 'pt_BR'),
		('c3', 'Name', 'uw', 'u', 'default', ' English '),
		('c4', 'Native', 'uw', 'u', 'default', 'Español'),
		('c5', 'Folded', 'uw', 'u', 'default', 'cestina'),
		('c6', 'Junk', 'uw', 'u', 'default', 'Englisch'),
		('c7', 'Empty', 'uw', 'u', 'default', '')`)
	q.exec(`INSERT INTO posts (id, campaign_id, title, created_by, tenant_id) VALUES
		('p1', 'c1', 'one', 'u', 'default'), ('p6', 'c6', 'six', 'u', 'default')`)

	q.execFile(campaignLanguageUp)
	q.execFile(postLanguageUp)

	got := q.scanString(`SELECT string_agg(id || ':' || language, ',' ORDER BY id) FROM campaigns WHERE id LIKE 'c%'`)
	if want := "c1:de,c2:pt,c3:en,c4:es,c5:cs,c6:,c7:"; got != want {
		t.Errorf("campaign languages = %q, want %q", got, want)
	}
	got = q.scanString(`SELECT string_agg(id || ':' || language || ':' || language_kept, ',' ORDER BY id) FROM posts`)
	if want := "p1:de:,p6::"; got != want {
		t.Errorf("post languages = %q, want %q", got, want)
	}
}
