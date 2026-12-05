package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"wanctl/internal/transport"
)

func assertPGErrorCode(t *testing.T, err error, wantCode, wantConstraint string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL error SQLSTATE %s (constraint %q), got nil", wantCode, wantConstraint)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (SQLSTATE %s), got %T: %v", wantCode, err, err)
	}
	if pgErr.Code != wantCode {
		t.Fatalf("SQLSTATE = %q (constraint=%q, msg=%q), want %q", pgErr.Code, pgErr.ConstraintName, pgErr.Message, wantCode)
	}
	if wantConstraint != "" && pgErr.ConstraintName != wantConstraint {
		t.Fatalf("constraint = %q, want %q (SQLSTATE=%s, msg=%q)", pgErr.ConstraintName, wantConstraint, pgErr.Code, pgErr.Message)
	}
}

func assertEmptyJSONArray(t *testing.T, label string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: json.Marshal failed: %v", label, err)
	}
	if string(b) != "[]" {
		t.Fatalf("%s: JSON = %s, want [] (non-nil empty slice)", label, b)
	}
}

func TestPGAdminMigrationsBootstrapIdempotentAndRollback(t *testing.T) {
	db := deviceIDTestDB(t)
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("initial runMigrations: %v", err)
	}

	paths, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	var wantVersions []int
	for _, p := range paths {
		prefix, _, _ := strings.Cut(filepath.Base(p), "_")
		v, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("parse version %q: %v", p, err)
		}
		wantVersions = append(wantVersions, v)
	}
	slices.Sort(wantVersions)
	if len(wantVersions) < 16 {
		t.Fatalf("expected at least 16 embedded migrations, got %v", wantVersions)
	}

	readApplied := func() map[int]time.Time {
		t.Helper()
		rows, err := db.Query(`SELECT version, applied_at FROM schema_migrations ORDER BY version`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int]time.Time{}
		for rows.Next() {
			var v int
			var at time.Time
			if err := rows.Scan(&v, &at); err != nil {
				t.Fatal(err)
			}
			out[v] = at
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	first := readApplied()
	if len(first) != len(wantVersions) {
		t.Fatalf("applied count = %d, want %d (%v)", len(first), len(wantVersions), first)
	}
	for _, v := range wantVersions {
		if _, ok := first[v]; !ok {
			t.Fatalf("missing recorded migration version %d", v)
		}
	}

	// Verify all expected base tables exist in the isolated schema.
	for _, table := range []string{
		"schema_migrations", "users", "devices", "tokens", "acl", "audit",
		"doc_groups", "docs", "device_lark_approval", "invites", "friends",
		"notify_webhook", "notify_health", "device_notify", "access_requests",
		"delegation_requests", "delegation_devices", "delegation_jobs",
		"oauth_clients", "oauth_refresh_tokens", "contact_emails",
		"email_confirmations", "approval_phone", "scoped_tokens",
	} {
		var exists bool
		if err := db.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1)`,
			table,
		).Scan(&exists); err != nil || !exists {
			t.Fatalf("table %q missing after bootstrap (exists=%v err=%v)", table, exists, err)
		}
	}

	// Verify key unique/partial indexes exist, and dropped alias index is gone.
	for _, idx := range []string{
		"users_namespace_key",
		"users_provider_provider_subject_key",
		"invites_pending_github_login_key",
		"friends_pair_key",
		"access_requests_open_key",
		"devices_owner_namespace_device_id_key",
		"tokens_hash_key",
		"doc_groups_slug_key",
		"docs_slug_key",
	} {
		var exists bool
		if err := db.QueryRow(
			`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = $1)`,
			idx,
		).Scan(&exists); err != nil || !exists {
			t.Fatalf("index %q missing after bootstrap (exists=%v err=%v)", idx, exists, err)
		}
	}
	var legacyAliasIdx bool
	if err := db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'devices_owner_namespace_alias_key')`,
	).Scan(&legacyAliasIdx); err != nil || legacyAliasIdx {
		t.Fatalf("007_device_id.sql should have dropped devices_owner_namespace_alias_key (exists=%v err=%v)", legacyAliasIdx, err)
	}

	// Re-running migrations is strictly idempotent and leaves applied_at untouched.
	if err := runMigrations(db, migrationFiles); err != nil {
		t.Fatalf("second runMigrations: %v", err)
	}
	second := readApplied()
	if len(second) != len(first) {
		t.Fatalf("second run changed migration count: %d vs %d", len(second), len(first))
	}
	for v, at := range first {
		if !second[v].Equal(at) {
			t.Fatalf("migration %d applied_at changed on rerun: %v vs %v", v, second[v], at)
		}
	}

	// A failing migration rolls back its DDL transactionally and is not recorded.
	brokenFS := fstest.MapFS{
		"migrations/099_broken.sql": &fstest.MapFile{
			Data: []byte(`CREATE TABLE should_rollback (id int); INSERT INTO no_such_table_xyz VALUES (1);`),
		},
	}
	for _, p := range paths {
		b, err := fs.ReadFile(migrationFiles, p)
		if err != nil {
			t.Fatal(err)
		}
		brokenFS[p] = &fstest.MapFile{Data: b}
	}
	if err := runMigrations(db, brokenFS); err == nil || !strings.Contains(err.Error(), "099_broken.sql") {
		t.Fatalf("broken migration err = %v, want error citing 099_broken.sql", err)
	}
	afterFail := readApplied()
	if _, ok := afterFail[99]; ok {
		t.Fatal("failed migration 99 was recorded in schema_migrations")
	}
	var leakedTable bool
	if err := db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'should_rollback')`,
	).Scan(&leakedTable); err != nil || leakedTable {
		t.Fatalf("failed migration DDL leaked table should_rollback (exists=%v err=%v)", leakedTable, err)
	}
}

func TestPGAdminResolveIdentityHeaderGitHubAndConflicts(t *testing.T) {
	p, db, _ := pgDeviceIDStore(t)

	emptyUsers, err := p.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListUsers(empty)", emptyUsers)

	if _, err := p.RoleForNamespace("nobody"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RoleForNamespace(nobody) = %v, want sql.ErrNoRows", err)
	}
	if _, _, err := p.ResolveIdentity("header", "   ", "", "", "portal"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty subject err = %v, want sql.ErrNoRows", err)
	}
	if _, _, err := p.ResolveIdentity("oidc", "subj-1", "alice", "Alice", "portal"); err == nil {
		t.Fatal("unsupported provider succeeded")
	}

	// Header provider derivation, idempotency, conflict protection, and reserved namespaces.
	ns, role, err := p.ResolveIdentity("HEADER", "Alice.Smith@Example.COM", "", "", "portal")
	if err != nil || ns != "alice-smith" || role != "user" {
		t.Fatalf("header resolve = (%q, %q, %v)", ns, role, err)
	}
	if ns2, role2, err := p.ResolveIdentity("header", "Alice.Smith@Example.COM", "", "", "portal"); err != nil || ns2 != "alice-smith" || role2 != "user" {
		t.Fatalf("header re-resolve = (%q, %q, %v)", ns2, role2, err)
	}
	if u, err := p.ResolveUser("carol@example.com"); err != nil || u != "carol" {
		t.Fatalf("ResolveUser = (%q, %v)", u, err)
	}
	if _, _, err := p.ResolveIdentity("header", "alice.smith@other.org", "", "", "portal"); !errors.Is(err, ErrNamespaceConflict) {
		t.Fatalf("header namespace collision err = %v, want ErrNamespaceConflict", err)
	}
	var ownerSubj string
	if err := db.QueryRow(`SELECT provider_subject FROM users WHERE namespace='alice-smith'`).Scan(&ownerSubj); err != nil || ownerSubj != "Alice.Smith@Example.COM" {
		t.Fatalf("collision relinked alice-smith to %q (err=%v)", ownerSubj, err)
	}
	for _, tc := range []struct{ subj, reserved string }{
		{"portal@example.com", ""},
		{"PORTAL@example.com", ""},
		{"sysadmin@example.com", "SysAdmin"},
		{"---", ""},
	} {
		if _, _, err := p.ResolveIdentity("header", tc.subj, "", "", tc.reserved); !errors.Is(err, ErrNamespaceConflict) {
			t.Fatalf("reserved header (%q, %q) err = %v, want ErrNamespaceConflict", tc.subj, tc.reserved, err)
		}
	}

	// GitHub validation rejections.
	for _, tc := range []struct{ subj, login, reserved string }{
		{"not-decimal", "alice", "portal"},
		{"2001", "", "portal"},
		{"2001", "bad_login", "portal"},
		{"2001", "portal", ""},
		{"2001", "reserved-ns", "RESERVED-NS"},
	} {
		if _, _, err := p.ResolveIdentity("github", tc.subj, tc.login, "", tc.reserved); err == nil {
			t.Fatalf("invalid github (%+v) succeeded", tc)
		}
	}

	// First GitHub identity when no admin exists becomes admin without invite (even with header users present).
	ns, role, err = p.ResolveIdentity("github", "2001", "Root-GH", "", "portal")
	if err != nil || ns != "root-gh" || role != "admin" {
		t.Fatalf("first github admin = (%q, %q, %v)", ns, role, err)
	}
	var rootName string
	if err := db.QueryRow(`SELECT name FROM users WHERE namespace='root-gh'`).Scan(&rootName); err != nil || rootName != "root-gh" {
		t.Fatalf("default profile name = (%q, %v), want root-gh", rootName, err)
	}

	// Second GitHub user without invite returns ErrPendingInvite and writes no user row.
	if _, _, err := p.ResolveIdentity("github", "2002", "bob-dev", "Bob", "portal"); !errors.Is(err, ErrPendingInvite) {
		t.Fatalf("uninvited github err = %v, want ErrPendingInvite", err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM users WHERE namespace='bob-dev'`); n != 0 {
		t.Fatalf("uninvited user inserted %d rows", n)
	}

	// Case-insensitive invite match admits user and marks invite consumed.
	inv, err := p.CreateInvite("bob-dev")
	if err != nil {
		t.Fatal(err)
	}
	ns, role, err = p.ResolveIdentity("github", "2002", "Bob-Dev", "Bob Dev", "portal")
	if err != nil || ns != "bob-dev" || role != "user" {
		t.Fatalf("invited github = (%q, %q, %v)", ns, role, err)
	}
	var usedBy sql.NullString
	var usedAt sql.NullTime
	if err := db.QueryRow(`SELECT used_at, used_by_namespace FROM invites WHERE id = $1`, inv.ID).Scan(&usedAt, &usedBy); err != nil || !usedAt.Valid || usedBy.String != "bob-dev" {
		t.Fatalf("invite consumption state = (usedAt=%+v, usedBy=%+v, err=%v)", usedAt, usedBy, err)
	}

	// Existing GitHub subject keeps its immutable namespace even if GitHub login changes.
	if ns, role, err := p.ResolveIdentity("github", "2002", "bob-renamed", "Bob", "portal"); err != nil || ns != "bob-dev" || role != "user" {
		t.Fatalf("re-resolve renamed github = (%q, %q, %v), want (bob-dev, user, nil)", ns, role, err)
	}

	// Namespace conflict inside resolveGitHubIdentity rolls back and leaves the new invite unused.
	conflictInv, err := p.CreateInvite("bob-dev")
	if err != nil {
		t.Fatalf("create second invite after prior consumed: %v", err)
	}
	if _, _, err := p.ResolveIdentity("github", "2003", "bob-dev", "Impostor", "portal"); !errors.Is(err, ErrNamespaceConflict) {
		t.Fatalf("github namespace collision err = %v, want ErrNamespaceConflict", err)
	}
	var conflictUsed sql.NullTime
	if err := db.QueryRow(`SELECT used_at FROM invites WHERE id = $1`, conflictInv.ID).Scan(&conflictUsed); err != nil || conflictUsed.Valid {
		t.Fatalf("failed github admission consumed invite: used_at=%+v err=%v", conflictUsed, err)
	}

	// Disabled account check blocks both github and header sign-in until re-enabled.
	for _, tc := range []struct{ prov, subj, login, ns string }{
		{"github", "2002", "bob-dev", "bob-dev"},
		{"header", "Alice.Smith@Example.COM", "", "alice-smith"},
	} {
		if _, found, err := p.SetAccountDisabled(tc.ns, true); err != nil || !found {
			t.Fatalf("disable %s: %v %v", tc.ns, found, err)
		}
		if _, _, err := p.ResolveIdentity(tc.prov, tc.subj, tc.login, "", "portal"); !errors.Is(err, ErrAccountDisabled) {
			t.Fatalf("disabled %s resolve = %v, want ErrAccountDisabled", tc.ns, err)
		}
		if _, found, err := p.SetAccountDisabled(tc.ns, false); err != nil || !found {
			t.Fatalf("enable %s: %v %v", tc.ns, found, err)
		}
		if gotNS, _, err := p.ResolveIdentity(tc.prov, tc.subj, tc.login, "", "portal"); err != nil || gotNS != tc.ns {
			t.Fatalf("re-enabled %s resolve = (%q, %v)", tc.ns, gotNS, err)
		}
	}

	// RoleForNamespace and sorted ListUsers.
	if r, err := p.RoleForNamespace("root-gh"); err != nil || r != "admin" {
		t.Fatalf("RoleForNamespace(root-gh) = (%q, %v)", r, err)
	}
	if r, err := p.RoleForNamespace("bob-dev"); err != nil || r != "user" {
		t.Fatalf("RoleForNamespace(bob-dev) = (%q, %v)", r, err)
	}
	users, err := p.ListUsers()
	if err != nil {
		t.Fatal(err)
	}
	wantUsers := []string{"alice-smith", "bob-dev", "carol", "root-gh"}
	if !slices.Equal(users, wantUsers) {
		t.Fatalf("ListUsers = %v, want %v", users, wantUsers)
	}

	// Direct SQL unique indexes on users.
	_, err = db.Exec(`INSERT INTO users (provider, provider_subject, namespace, role) VALUES ('github', '9999', 'bob-dev', 'user')`)
	assertPGErrorCode(t, err, "23505", "users_namespace_key")

	// Note: omit wantConstraint here because migration 001's legacy single-column unique index
	// on the renamed provider_subject column has an earlier OID than users_provider_provider_subject_key.
	_, err = db.Exec(`INSERT INTO users (provider, provider_subject, namespace, role) VALUES ('github', '2001', 'other-ns', 'user')`)
	assertPGErrorCode(t, err, "23505", "")
}

func TestPGAdminConcurrentFirstGitHubBootstrapSingleAdmin(t *testing.T) {
	p, _, _ := pgDeviceIDStore(t)

	const workers = 6
	type outcome struct {
		ns, role string
		err      error
	}
	outcomes := make([]outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(idx int) {
			defer wg.Done()
			<-start
			ns, role, err := p.ResolveIdentity("github", fmt.Sprintf("300%d", idx), fmt.Sprintf("founder-%d", idx), "", "portal")
			outcomes[idx] = outcome{ns, role, err}
		}(i)
	}
	close(start)
	wg.Wait()

	admins, pending := 0, 0
	for i, o := range outcomes {
		switch {
		case o.err == nil && o.role == "admin":
			admins++
		case errors.Is(o.err, ErrPendingInvite):
			pending++
		default:
			t.Fatalf("worker %d unexpected outcome: %+v", i, o)
		}
	}
	if admins != 1 || pending != workers-1 {
		t.Fatalf("admins=%d pending=%d, want 1 and %d (%+v)", admins, pending, workers-1, outcomes)
	}
	if n := countRows(t, p, `SELECT count(*) FROM users`); n != 1 {
		t.Fatalf("users count after concurrent bootstrap = %d, want 1", n)
	}
}

func TestPGAdminInvitesLifecycleAndPartialUniqueIndex(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	empty, err := p.ListInvites()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListInvites(empty)", empty)

	for _, bad := range []string{"", "   ", "bad_login", "a@b", "a/b"} {
		if _, err := p.CreateInvite(bad); !errors.Is(err, ErrInviteLogin) {
			t.Fatalf("CreateInvite(%q) err = %v, want ErrInviteLogin", bad, err)
		}
	}

	inv1, err := p.CreateInvite("  Dev-One  ")
	if err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	if inv1.ID <= 0 || inv1.GitHubLogin != "dev-one" || inv1.CreatedAt.IsZero() || inv1.UsedAt != nil || inv1.UsedByNamespace != "" || inv1.HasCode {
		t.Fatalf("inv1 = %+v", inv1)
	}

	// Duplicate pending invite hits partial unique index invites_pending_github_login_key.
	_, err = p.CreateInvite("DEV-ONE")
	assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")

	// CHECK (code_hash IS NOT NULL OR github_login IS NOT NULL).
	_, err = db.Exec(`INSERT INTO invites (invited_by) VALUES ('admin')`)
	assertPGErrorCode(t, err, "23514", "")

	// Legacy code-based invite sets HasCode=true without exposing code_hash; ordering is id DESC.
	codeHash := HashToken("wanctl_synthetic_invite_code")
	exec(`INSERT INTO invites (code_hash, invited_by) VALUES ($1, 'admin')`, codeHash)
	list, err := p.ListInvites()
	if err != nil || len(list) != 2 || !list[0].HasCode || list[0].GitHubLogin != "" || list[1].ID != inv1.ID {
		t.Fatalf("ListInvites = (%+v, %v)", list, err)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), codeHash) {
		t.Fatalf("ListInvites JSON leaked code_hash: %s", raw)
	}

	// RevokeInvite deletes pending invites only, is false on repeat or unknown ID.
	if ok, err := p.RevokeInvite(inv1.ID); err != nil || !ok {
		t.Fatalf("RevokeInvite(inv1) = (%v, %v), want true", ok, err)
	}
	if ok, err := p.RevokeInvite(inv1.ID); err != nil || ok {
		t.Fatalf("second RevokeInvite(inv1) = (%v, %v), want false", ok, err)
	}
	if ok, err := p.RevokeInvite(999999); err != nil || ok {
		t.Fatalf("RevokeInvite(unknown) = (%v, %v), want false", ok, err)
	}

	// Re-inviting after revoke succeeds.
	inv2, err := p.CreateInvite("dev-one")
	if err != nil || inv2.ID <= inv1.ID {
		t.Fatalf("re-invite after revoke = (%+v, %v)", inv2, err)
	}

	// Consumed invite cannot be revoked and does not block a new pending invite (partial index WHERE used_at IS NULL).
	exec(`UPDATE invites SET used_at = now(), used_by_namespace = 'dev-one' WHERE id = $1`, inv2.ID)
	if ok, err := p.RevokeInvite(inv2.ID); err != nil || ok {
		t.Fatalf("RevokeInvite(used) = (%v, %v), want false", ok, err)
	}
	if n := countRows(t, p, fmt.Sprintf(`SELECT count(*) FROM invites WHERE id = %d`, inv2.ID)); n != 1 {
		t.Fatal("RevokeInvite deleted a consumed invite")
	}
	if inv3, err := p.CreateInvite("dev-one"); err != nil || inv3.ID <= inv2.ID {
		t.Fatalf("re-invite after consumption = (%+v, %v)", inv3, err)
	}
}

func TestPGAdminTokensIssueListRevokeAndResolve(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob")

	empty, err := p.ListTokens("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListTokens(empty)", empty)

	rawPerm, err := p.IssueToken("alice", "cli", 0)
	if err != nil {
		t.Fatalf("IssueToken permanent: %v", err)
	}
	if !strings.HasPrefix(rawPerm, "wanctl_") || len(rawPerm) != len("wanctl_")+40 {
		t.Fatalf("unexpected token format/len: %q (%d)", rawPerm, len(rawPerm))
	}
	if n := countRows(t, p, fmt.Sprintf(`SELECT count(*) FROM tokens WHERE hash = '%s'`, HashToken(rawPerm))); n != 1 {
		t.Fatalf("hashed token row count = %d, want 1", n)
	}
	var rawCount int
	if err := db.QueryRow(`SELECT count(*) FROM tokens WHERE hash = $1`, rawPerm).Scan(&rawCount); err != nil || rawCount != 0 {
		t.Fatalf("raw token leaked into tokens.hash: count=%d err=%v", rawCount, err)
	}
	if ns, ok := p.Resolve(rawPerm); !ok || ns != "alice" {
		t.Fatalf("Resolve(rawPerm) = (%q, %v), want (alice, true)", ns, ok)
	}

	rawTemp, err := p.IssueToken("alice", "temp-7d", 7)
	if err != nil {
		t.Fatalf("IssueToken 7d: %v", err)
	}
	var expiresAt time.Time
	if err := db.QueryRow(`SELECT expires_at FROM tokens WHERE hash = $1`, HashToken(rawTemp)).Scan(&expiresAt); err != nil {
		t.Fatal(err)
	}
	if d := time.Until(expiresAt); d < 6*24*time.Hour || d > 8*24*time.Hour {
		t.Fatalf("7-day token expires_at delta = %v", d)
	}
	if ns, ok := p.Resolve(rawTemp); !ok || ns != "alice" {
		t.Fatalf("Resolve(rawTemp) = (%q, %v), want (alice, true)", ns, ok)
	}

	// Expired token is rejected immediately by Resolve.
	exec(`UPDATE tokens SET expires_at = now() - interval '1 second' WHERE hash = $1`, HashToken(rawTemp))
	if ns, ok := p.Resolve(rawTemp); ok {
		t.Fatalf("expired token resolved to %q", ns)
	}

	// Delegated tokens (kind='delegated') are rejected by Resolve.
	delegRaw := "wanctl_synthetic_delegated_token_001"
	exec(`INSERT INTO tokens (namespace, kind, hash, label) VALUES ('alice', 'delegated', $1, 'del')`, HashToken(delegRaw))
	if ns, ok := p.Resolve(delegRaw); ok {
		t.Fatalf("delegated token resolved via Resolve to %q", ns)
	}

	// Duplicate hash triggers tokens_hash_key.
	_, err = db.Exec(`INSERT INTO tokens (namespace, kind, hash) VALUES ('bob', 'access', $1)`, HashToken(rawPerm))
	assertPGErrorCode(t, err, "23505", "tokens_hash_key")

	// ListTokens returns rows ordered by id DESC, with non-nil [] devices and no hash exposure.
	rows, err := p.ListTokens("alice")
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListTokens(alice) = (%+v, %v), want 3 rows", rows, err)
	}
	if rows[0]["label"] != "del" || rows[1]["label"] != "temp-7d" || rows[2]["label"] != "cli" {
		t.Fatalf("ListTokens order = %+v", rows)
	}
	if _, hasHash := rows[2]["hash"]; hasHash {
		t.Fatalf("ListTokens exposed hash field: %+v", rows[2])
	}
	assertEmptyJSONArray(t, "ListTokens devices", rows[2]["devices"])
	if rows[2]["expires_at"] != nil || rows[2]["revoked_at"] != nil {
		t.Fatalf("permanent unrevoked token timestamps = %+v", rows[2])
	}
	if bobRows, err := p.ListTokens("bob"); err != nil || len(bobRows) != 0 {
		t.Fatalf("namespace leak to bob ListTokens: %+v %v", bobRows, err)
	}

	// RevokeToken is namespace-scoped, immediate on Resolve, and preserves original revoked_at on repeat.
	cliID := rows[2]["id"].(int)
	if err := p.RevokeToken("bob", cliID); err != nil {
		t.Fatal(err)
	}
	if ns, ok := p.Resolve(rawPerm); !ok || ns != "alice" {
		t.Fatalf("wrong-namespace RevokeToken killed alice's token: (%q, %v)", ns, ok)
	}
	if err := p.RevokeToken("alice", cliID); err != nil {
		t.Fatal(err)
	}
	if ns, ok := p.Resolve(rawPerm); ok {
		t.Fatalf("revoked token still resolved to %q", ns)
	}
	pastRevoked := time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
	exec(`UPDATE tokens SET revoked_at = $1 WHERE id = $2`, pastRevoked, cliID)
	if err := p.RevokeToken("alice", cliID); err != nil {
		t.Fatal(err)
	}
	var gotRevoked time.Time
	if err := db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = $1`, cliID).Scan(&gotRevoked); err != nil || !gotRevoked.Equal(pastRevoked) {
		t.Fatalf("repeat RevokeToken overwrote revoked_at: got %v, want %v (err=%v)", gotRevoked, pastRevoked, err)
	}
}

func TestPGAdminRemoveDeviceAndListDevices(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob")

	emptyDevs, err := p.ListDevices("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListDevices(empty)", emptyDevs)

	if _, err := p.FriendRequest("alice", "bob", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.FriendAccept("bob", "alice"); err != nil {
		t.Fatal(err)
	}

	dev1, dev2 := uuid.NewString(), uuid.NewString()
	fp1 := transport.Fingerprint([]byte("dev-1-cert"))
	fp2 := transport.Fingerprint([]byte("dev-2-cert"))
	if _, err := p.RegisterDevice("alice", dev1, "Alpha Host", fp1); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RegisterDevice("alice", dev2, "Beta Host", fp2); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetDeviceAlias("alice", dev1, "My Lab Box"); err != nil {
		t.Fatal(err)
	}

	// Legacy same-name devices across alice and bob exercise UNION ALL + markAmbiguousDevices.
	p.UpsertDevice("alice", "shared-box", fp1)
	p.UpsertDevice("bob", "shared-box", fp2)

	if _, err := p.GrantACL("alice", dev1, "bob", true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GrantACL("alice", dev2, "bob", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GrantACL("alice", "shared-box", "bob", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetApprovalPhone("alice", dev1); err != nil {
		t.Fatal(err)
	}
	p.Audit("alice", dev1, "dial")

	// ListDevices(bob) merges owned + shared, ordered by display_name, shared, owner_namespace, device_id.
	bobDevs, err := p.ListDevices("bob")
	if err != nil || len(bobDevs) != 4 {
		t.Fatalf("ListDevices(bob) = (%+v, %v), want 4 devices", bobDevs, err)
	}
	if bobDevs[0]["device_id"] != dev1 || bobDevs[0]["shared"] != true || bobDevs[0]["manage"] != true || bobDevs[0]["perms"] != SharedGrant || bobDevs[0]["alias"] != "My Lab Box" {
		t.Fatalf("bobDevs[0] = %+v", bobDevs[0])
	}
	if bobDevs[1]["device_id"] != dev2 || bobDevs[1]["manage"] != false {
		t.Fatalf("bobDevs[1] = %+v", bobDevs[1])
	}
	// Owned shared-box sorts before shared shared-box (shared=false < true), both marked ambiguous.
	if bobDevs[2]["name"] != "shared-box" || bobDevs[2]["shared"] != false || bobDevs[2]["owner"] != "bob" || bobDevs[2]["ambiguous"] != true {
		t.Fatalf("bobDevs[2] = %+v", bobDevs[2])
	}
	if _, hasPerms := bobDevs[2]["perms"]; hasPerms {
		t.Fatalf("owned device unexpectedly included perms: %+v", bobDevs[2])
	}
	if _, hasDevID := bobDevs[2]["device_id"]; hasDevID {
		t.Fatalf("legacy device unexpectedly included device_id: %+v", bobDevs[2])
	}
	if bobDevs[3]["name"] != "shared-box" || bobDevs[3]["shared"] != true || bobDevs[3]["owner"] != "alice" || bobDevs[3]["ambiguous"] != true {
		t.Fatalf("bobDevs[3] = %+v", bobDevs[3])
	}

	// RemoveDevice removes devices row (with its alias), acl rows, and approval_phone,
	// leaving sibling devices, other namespaces, and historical audit rows intact.
	if err := p.RemoveDevice("alice", dev1); err != nil {
		t.Fatalf("RemoveDevice(dev1): %v", err)
	}
	if _, err := p.ResolveDeviceTargetStrict("alice", dev1); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("removed device still resolved: %v", err)
	}
	aliases, err := p.ListDeviceAliases("alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := aliases[dev1]; exists {
		t.Fatalf("removed device alias remained: %+v", aliases)
	}
	if _, ok := p.ACLGrant("bob", "alice", dev1); ok {
		t.Fatal("removed device ACL survived")
	}
	if n := countRows(t, p, fmt.Sprintf(`SELECT count(*) FROM acl WHERE owner_namespace='alice' AND device='%s'`, dev1)); n != 0 {
		t.Fatalf("acl rows remained after RemoveDevice: %d", n)
	}
	if phone, err := p.ApprovalPhone("alice"); err != nil || phone.Device != "" {
		t.Fatalf("approval_phone survived RemoveDevice: (%+v, %v)", phone, err)
	}
	if _, ok := p.ACLGrant("bob", "alice", dev2); !ok {
		t.Fatal("sibling device ACL was touched by RemoveDevice")
	}
	if n := countRows(t, p, fmt.Sprintf(`SELECT count(*) FROM audit WHERE namespace='alice' AND device='%s'`, dev1)); n != 1 {
		t.Fatalf("audit history dropped by RemoveDevice: %d", n)
	}

	// Removing alice's legacy shared-box leaves bob's same-name device untouched.
	if err := p.RemoveDevice("alice", "shared-box"); err != nil {
		t.Fatalf("RemoveDevice(shared-box): %v", err)
	}
	if id, err := p.ResolveDeviceTargetStrict("bob", "shared-box"); err != nil || id != "shared-box" {
		t.Fatalf("bob's shared-box affected: (%q, %v)", id, err)
	}
	if err := p.RemoveDevice("alice", "nonexistent"); err != nil {
		t.Fatalf("RemoveDevice(nonexistent): %v", err)
	}

	// Real foreign-key constraint enforcement check: scoped_tokens.token_id -> tokens(id).
	_, err = db.Exec(`INSERT INTO scoped_tokens (token_id, namespace, device_id, device_fp, command) VALUES (999999, 'alice', $1, $2, 'uptime')`, dev2, fp2)
	assertPGErrorCode(t, err, "23503", "")
}

func TestPGAdminListAuditOrderingNullCoalesceIsolationAndCap(t *testing.T) {
	p, _, exec := pgDeviceIDStore(t)

	empty, err := p.ListAudit("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListAudit(empty)", empty)

	// NULL device and event columns coalesce cleanly to empty strings.
	exec(`INSERT INTO audit (namespace, device, event) VALUES ('alice', NULL, NULL)`)
	nullRows, err := p.ListAudit("alice")
	if err != nil || len(nullRows) != 1 || nullRows[0]["device"] != "" || nullRows[0]["event"] != "" {
		t.Fatalf("NULL coalesce ListAudit = (%+v, %v)", nullRows, err)
	}
	if ts, ok := nullRows[0]["ts"].(time.Time); !ok || ts.IsZero() {
		t.Fatalf("audit ts = %#v, want non-zero time.Time", nullRows[0]["ts"])
	}

	// Another namespace's events never appear in alice's feed.
	p.Audit("bob", "bob-box", "bob-only-event")

	// Insert 105 events for alice to verify ORDER BY id DESC LIMIT 100.
	for i := 1; i <= 105; i++ {
		p.Audit("alice", "dev-1", fmt.Sprintf("ev-%03d", i))
	}
	rows, err := p.ListAudit("alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 100 {
		t.Fatalf("ListAudit len = %d, want 100 (hard LIMIT)", len(rows))
	}
	if rows[0]["event"] != "ev-105" || rows[0]["device"] != "dev-1" {
		t.Fatalf("newest audit row = %+v, want ev-105", rows[0])
	}
	if rows[99]["event"] != "ev-006" {
		t.Fatalf("oldest returned audit row = %+v, want ev-006", rows[99])
	}
	for _, row := range rows {
		if row["event"] == "bob-only-event" {
			t.Fatal("bob's audit event leaked into alice's ListAudit")
		}
	}

	bobRows, err := p.ListAudit("bob")
	if err != nil || len(bobRows) != 1 || bobRows[0]["event"] != "bob-only-event" {
		t.Fatalf("ListAudit(bob) = (%+v, %v)", bobRows, err)
	}
}
