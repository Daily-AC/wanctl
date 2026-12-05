package relay

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	legacyV030InviteInsertSQL = `INSERT INTO invites (github_login, invited_by) VALUES ($1, NULLIF($2, ''))
		ON CONFLICT (github_login) WHERE used_at IS NULL DO NOTHING`
	currentInviteInsertSQL = `INSERT INTO invites (github_login, invited_by) VALUES (lower(btrim($1)), NULLIF($2, ''))
		ON CONFLICT (lower(github_login)) WHERE used_at IS NULL DO NOTHING`
)

func assertInviteUniqueIndexesExist(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, want := range []struct {
		name    string
		exprSub string
	}{
		{name: "invites_pending_github_login_key", exprSub: "btree (lower(github_login))"},
		{name: "invites_pending_github_login_compat_key", exprSub: "btree (github_login)"},
	} {
		var def string
		err := db.QueryRow(
			`SELECT indexdef
			   FROM pg_indexes
			  WHERE schemaname = current_schema()
			    AND tablename = 'invites'
			    AND indexname = $1`,
			want.name,
		).Scan(&def)
		if err != nil {
			t.Fatalf("expected index %q on invites: %v", want.name, err)
		}
		if !strings.HasPrefix(def, "CREATE UNIQUE INDEX ") {
			t.Fatalf("index %q is not UNIQUE: %s", want.name, def)
		}
		if !strings.Contains(def, want.exprSub) || !strings.Contains(def, "used_at IS NULL") {
			t.Fatalf("index %q definition = %q, want %q and WHERE used_at IS NULL", want.name, def, want.exprSub)
		}
	}
}

func assertNoSQLState42P10(t *testing.T, label string, err error) {
	t.Helper()
	if err == nil {
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P10" {
		t.Fatalf("%s failed with PostgreSQL SQLSTATE 42P10 (missing ON CONFLICT arbiter index): %s", label, pgErr.Message)
	}
	t.Fatalf("%s failed: %v", label, err)
}

func execRowsAffected(t *testing.T, db *sql.DB, label, query string, args ...any) int64 {
	t.Helper()
	res, err := db.Exec(query, args...)
	assertNoSQLState42P10(t, label, err)
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("%s RowsAffected: %v", label, err)
	}
	return n
}

func TestPGMigration017_InvitesRollbackCompat(t *testing.T) {
	t.Run("FreshMigrationsThrough17", func(t *testing.T) {
		db := deviceIDTestDB(t)
		if err := runMigrations(db, migrationFiles); err != nil {
			t.Fatalf("runMigrations: %v", err)
		}

		var has17 bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = 17)`).Scan(&has17); err != nil || !has17 {
			t.Fatalf("migration 17 not recorded (exists=%v, err=%v)", has17, err)
		}

		assertInviteUniqueIndexesExist(t, db)

		// v0.30.0 legacy SQL inserts 1 row on first pending login.
		if n := execRowsAffected(t, db, "legacy first insert", legacyV030InviteInsertSQL, "alice", "admin"); n != 1 {
			t.Fatalf("legacy first insert rows = %d, want 1", n)
		}

		// v0.30.0 legacy SQL returns 0 rows (no error, specifically no SQLSTATE 42P10)
		// on an exact duplicate pending login.
		if n := execRowsAffected(t, db, "legacy exact duplicate", legacyV030InviteInsertSQL, "alice", ""); n != 0 {
			t.Fatalf("legacy exact duplicate rows = %d, want 0", n)
		}
		if pending := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'alice' AND used_at IS NULL`); pending != 1 {
			t.Fatalf("pending alice count after exact duplicate = %d, want 1", pending)
		}

		// Mixed-case duplicate pending login is still rejected by the case-insensitive
		// unique index invites_pending_github_login_key (SQLSTATE 23505).
		_, err := db.Exec(`INSERT INTO invites (github_login, invited_by) VALUES ($1, 'admin')`, "Alice")
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")

		_, err = db.Exec(legacyV030InviteInsertSQL, "Alice", "admin")
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")

		// Current SQL deduplicates mixed-case pending logins cleanly via lower(github_login).
		if n := execRowsAffected(t, db, "current mixed-case duplicate", currentInviteInsertSQL, "Alice", "admin"); n != 0 {
			t.Fatalf("current mixed-case duplicate rows = %d, want 0", n)
		}

		// Re-inserting after used_at is set succeeds cleanly for the legacy path.
		if _, err := db.Exec(`UPDATE invites SET used_at = now() WHERE lower(github_login) = 'alice' AND used_at IS NULL`); err != nil {
			t.Fatalf("consume invite before legacy re-insert: %v", err)
		}
		if n := execRowsAffected(t, db, "legacy re-insert after consumption", legacyV030InviteInsertSQL, "alice", "admin"); n != 1 {
			t.Fatalf("legacy re-insert after consumption rows = %d, want 1", n)
		}
		if n := execRowsAffected(t, db, "legacy duplicate after re-insert", legacyV030InviteInsertSQL, "alice", "admin"); n != 0 {
			t.Fatalf("legacy duplicate after re-insert rows = %d, want 0", n)
		}

		// Re-inserting after used_at is set also succeeds cleanly for the new ON CONFLICT path.
		if _, err := db.Exec(`UPDATE invites SET used_at = now() WHERE lower(github_login) = 'alice' AND used_at IS NULL`); err != nil {
			t.Fatalf("consume invite before current re-insert: %v", err)
		}
		if n := execRowsAffected(t, db, "current re-insert after consumption", currentInviteInsertSQL, "Alice", "admin"); n != 1 {
			t.Fatalf("current re-insert after consumption rows = %d, want 1", n)
		}
		if n := execRowsAffected(t, db, "current duplicate after re-insert", currentInviteInsertSQL, "ALICE", ""); n != 0 {
			t.Fatalf("current duplicate after re-insert rows = %d, want 0", n)
		}
		if n := execRowsAffected(t, db, "legacy duplicate against current row", legacyV030InviteInsertSQL, "alice", ""); n != 0 {
			t.Fatalf("legacy duplicate against current row = %d, want 0", n)
		}

		if used := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'alice' AND used_at IS NOT NULL`); used != 2 {
			t.Fatalf("consumed alice invite count = %d, want 2", used)
		}
		if pending := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'alice' AND used_at IS NULL`); pending != 1 {
			t.Fatalf("pending alice invite count = %d, want 1", pending)
		}
	})

	t.Run("UpgradeFrom016To017", func(t *testing.T) {
		db := deviceIDTestDB(t)
		pre017FS, has017 := migrationPrefixFS(t, 16)
		if !has017 {
			t.Fatal("expected migration version >= 17 in embedded migrationFiles")
		}
		if err := runMigrations(db, pre017FS); err != nil {
			t.Fatalf("apply migrations through 16: %v", err)
		}
		if _, err := db.Exec(`INSERT INTO invites (github_login, invited_by) VALUES ('alice', 'admin'), ('Bob', 'admin')`); err != nil {
			t.Fatalf("seed pre-017 invites: %v", err)
		}

		if err := runMigrations(db, migrationFiles); err != nil {
			t.Fatalf("upgrade through migration 17: %v", err)
		}
		assertInviteUniqueIndexesExist(t, db)

		if n := execRowsAffected(t, db, "legacy duplicate post-upgrade (alice)", legacyV030InviteInsertSQL, "alice", ""); n != 0 {
			t.Fatalf("legacy duplicate post-upgrade (alice) rows = %d, want 0", n)
		}
		if n := execRowsAffected(t, db, "legacy duplicate post-upgrade (bob normalized)", legacyV030InviteInsertSQL, "bob", ""); n != 0 {
			t.Fatalf("legacy duplicate post-upgrade (bob) rows = %d, want 0", n)
		}
		_, err := db.Exec(legacyV030InviteInsertSQL, "Alice", "")
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")
	})
}
