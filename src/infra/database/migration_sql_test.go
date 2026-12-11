package database

import (
	"testing"

	"github.com/uptrace/bun"
)

// migrationSQL runs a migration test's SQL against its throwaway database,
// failing the test on any error.
type migrationSQL struct {
	t  *testing.T
	db *bun.DB
}

func newMigrationSQL(t *testing.T, db *bun.DB) migrationSQL {
	return migrationSQL{t: t, db: db}
}

func (q migrationSQL) exec(query string, args ...any) {
	q.t.Helper()
	if _, err := q.db.DB.ExecContext(q.t.Context(), query, args...); err != nil {
		q.t.Fatalf("exec %q: %v", query, err)
	}
}

// execFile runs one of the embedded migration files, e.g. to step a
// migration down and back up over seeded rows.
func (q migrationSQL) execFile(path string) {
	q.t.Helper()
	body, err := sqlMigrations.ReadFile(path)
	if err != nil {
		q.t.Fatalf("read %s: %v", path, err)
	}
	q.exec(string(body))
}

func (q migrationSQL) scanString(query string, args ...any) string {
	q.t.Helper()
	var s string
	if err := q.db.DB.QueryRowContext(q.t.Context(), query, args...).Scan(&s); err != nil {
		q.t.Fatalf("query %q: %v", query, err)
	}
	return s
}

func (q migrationSQL) scanInt(query string, args ...any) int {
	q.t.Helper()
	var n int
	if err := q.db.DB.QueryRowContext(q.t.Context(), query, args...).Scan(&n); err != nil {
		q.t.Fatalf("query %q: %v", query, err)
	}
	return n
}
