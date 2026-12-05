package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"wanctl/internal/transport"
)

func countRowsArgs(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("countRowsArgs(%q): %v", query, err)
	}
	return n
}

func hasTableColumn(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	var exists bool
	if err := db.QueryRow(
		`SELECT EXISTS (
		   SELECT 1
		     FROM information_schema.columns
		    WHERE table_schema = current_schema()
		      AND table_name = $1
		      AND column_name = $2
		 )`,
		table, column,
	).Scan(&exists); err != nil {
		t.Fatalf("hasTableColumn(%s.%s): %v", table, column, err)
	}
	return exists
}

func migrationPrefixFS(t *testing.T, maxVersion int) (fstest.MapFS, bool) {
	t.Helper()
	paths, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatalf("glob embedded migrations: %v", err)
	}
	subset := fstest.MapFS{}
	hasHigher := false
	for _, p := range paths {
		prefix, _, ok := strings.Cut(filepath.Base(p), "_")
		if !ok {
			t.Fatalf("unexpected migration filename %q", p)
		}
		v, err := strconv.Atoi(prefix)
		if err != nil {
			t.Fatalf("parse migration version %q: %v", p, err)
		}
		if v > maxVersion {
			hasHigher = true
			continue
		}
		b, err := fs.ReadFile(migrationFiles, p)
		if err != nil {
			t.Fatalf("read migration %q: %v", p, err)
		}
		subset[p] = &fstest.MapFile{Data: b}
	}
	return subset, hasHigher
}

func assertNoSingleColUniqueOnProviderSubject(t *testing.T, db *sql.DB) {
	t.Helper()
	rows, err := db.Query(
		`SELECT ic.relname::text, pg_get_indexdef(ix.indexrelid)
		   FROM pg_index ix
		   JOIN pg_class t ON t.oid = ix.indrelid
		   JOIN pg_namespace n ON n.oid = t.relnamespace
		   JOIN pg_class ic ON ic.oid = ix.indexrelid
		   LEFT JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ix.indkey[0]
		  WHERE n.nspname = current_schema()
		    AND t.relname = 'users'
		    AND ix.indisunique
		    AND ix.indnkeyatts = 1
		    AND (
		      a.attname = 'provider_subject'
		      OR (ix.indkey[0] = 0 AND pg_get_indexdef(ix.indexrelid) ILIKE '%provider_subject%')
		    )`,
	)
	if err != nil {
		t.Fatalf("inspect pg_index on users: %v", err)
	}
	defer rows.Close()
	var offenders []string
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			t.Fatal(err)
		}
		offenders = append(offenders, fmt.Sprintf("%s (%s)", name, def))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(offenders) > 0 {
		t.Fatalf("unexpected single-column unique index(es) on users(provider_subject): %v", offenders)
	}

	legacyIdx := "users_fei" + "shu_open_id_key"
	var legacyExists bool
	if err := db.QueryRow(
		`SELECT EXISTS (
		   SELECT 1 FROM pg_indexes
		    WHERE schemaname = current_schema()
		      AND tablename = 'users'
		      AND indexname = $1
		 )`,
		legacyIdx,
	).Scan(&legacyExists); err != nil {
		t.Fatalf("inspect pg_indexes for legacy index: %v", err)
	}
	if legacyExists {
		t.Fatalf("legacy single-column unique index %q still exists on users", legacyIdx)
	}
}

func assertNoPGError(t *testing.T, label string, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		t.Fatalf("%s leaked raw *pgconn.PgError (SQLSTATE=%s constraint=%q msg=%q): %v",
			label, pgErr.Code, pgErr.ConstraintName, pgErr.Message, err)
	}
}

func TestPGSchemaHardening_CrossProviderSameSubjectAllowed(t *testing.T) {
	p, db, _ := pgDeviceIDStore(t)

	// No legacy single-column unique index may remain on users(provider_subject).
	assertNoSingleColUniqueOnProviderSubject(t, db)

	// The composite unique index on (provider, provider_subject) must be intact.
	var isUnique bool
	var nKeyAtts int
	var col0, col1 string
	if err := db.QueryRow(
		`SELECT ix.indisunique, ix.indnkeyatts, a0.attname::text, a1.attname::text
		   FROM pg_index ix
		   JOIN pg_class t ON t.oid = ix.indrelid
		   JOIN pg_namespace n ON n.oid = t.relnamespace
		   JOIN pg_class ic ON ic.oid = ix.indexrelid
		   JOIN pg_attribute a0 ON a0.attrelid = t.oid AND a0.attnum = ix.indkey[0]
		   JOIN pg_attribute a1 ON a1.attrelid = t.oid AND a1.attnum = ix.indkey[1]
		  WHERE n.nspname = current_schema()
		    AND t.relname = 'users'
		    AND ic.relname = 'users_provider_provider_subject_key'`,
	).Scan(&isUnique, &nKeyAtts, &col0, &col1); err != nil {
		t.Fatalf("lookup users_provider_provider_subject_key: %v", err)
	}
	if !isUnique || nKeyAtts != 2 || col0 != "provider" || col1 != "provider_subject" {
		t.Fatalf("users_provider_provider_subject_key = (unique=%v, natts=%d, cols=[%s,%s]), want (true, 2, [provider,provider_subject])",
			isUnique, nKeyAtts, col0, col1)
	}

	// Resolving distinct users under different providers with the same decimal
	// subject (GitHub subjects require digits) must yield distinct namespaces.
	headerNS, headerRole, err := p.ResolveIdentity("header", "424242", "", "", "portal")
	if err != nil || headerNS != "424242" || headerRole != "user" {
		t.Fatalf("ResolveIdentity(header, 424242) = (%q, %q, %v)", headerNS, headerRole, err)
	}
	ghNS, ghRole, err := p.ResolveIdentity("github", "424242", "gh-shared-42", "GH Shared", "portal")
	if err != nil || ghNS != "gh-shared-42" || ghRole != "admin" {
		t.Fatalf("ResolveIdentity(github, 424242) = (%q, %q, %v)", ghNS, ghRole, err)
	}
	if headerNS == ghNS {
		t.Fatalf("cross-provider users collided on namespace %q", headerNS)
	}

	// Independent re-lookups and account-disable isolation across shared subject.
	if ns, role, err := p.ResolveIdentity("header", "424242", "", "", "portal"); err != nil || ns != headerNS || role != "user" {
		t.Fatalf("re-resolve header = (%q, %q, %v)", ns, role, err)
	}
	if ns, role, err := p.ResolveIdentity("github", "424242", "gh-shared-42", "GH Shared", "portal"); err != nil || ns != ghNS || role != "admin" {
		t.Fatalf("re-resolve github = (%q, %q, %v)", ns, role, err)
	}
	if _, found, err := p.SetAccountDisabled(headerNS, true); err != nil || !found {
		t.Fatalf("disable headerNS: found=%v err=%v", found, err)
	}
	if _, _, err := p.ResolveIdentity("header", "424242", "", "", "portal"); !errors.Is(err, ErrAccountDisabled) {
		t.Fatalf("disabled header resolve = %v, want ErrAccountDisabled", err)
	}
	if ns, role, err := p.ResolveIdentity("github", "424242", "gh-shared-42", "GH Shared", "portal"); err != nil || ns != ghNS || role != "admin" {
		t.Fatalf("disabling header user affected github user with same subject: (%q, %q, %v)", ns, role, err)
	}

	// Invited non-admin GitHub user sharing a subject with a header user.
	hdr2, _, err := p.ResolveIdentity("header", "525252", "", "", "portal")
	if err != nil || hdr2 != "525252" {
		t.Fatalf("ResolveIdentity(header, 525252) = (%q, %v)", hdr2, err)
	}
	if _, err := p.CreateInvite("gh-invited-52"); err != nil {
		t.Fatalf("CreateInvite: %v", err)
	}
	gh2, role2, err := p.ResolveIdentity("github", "525252", "gh-invited-52", "GH Invited", "portal")
	if err != nil || gh2 != "gh-invited-52" || role2 != "user" {
		t.Fatalf("ResolveIdentity(github, 525252) = (%q, %q, %v)", gh2, role2, err)
	}

	// Direct SQL inserts with an arbitrary non-decimal shared subject also succeed.
	if _, err := db.Exec(
		`INSERT INTO users (provider, provider_subject, namespace, role) VALUES
		   ('header', 'shared-subj-42', 'hdr-shared-42', 'user'),
		   ('github', 'shared-subj-42', 'gh-sql-42', 'user')`,
	); err != nil {
		t.Fatalf("cross-provider insert with shared-subj-42 failed: %v", err)
	}
	for _, tc := range []struct{ provider, wantNS string }{
		{"header", "hdr-shared-42"},
		{"github", "gh-sql-42"},
	} {
		var gotNS string
		if err := db.QueryRow(
			`SELECT namespace FROM users WHERE provider = $1 AND provider_subject = 'shared-subj-42'`,
			tc.provider,
		).Scan(&gotNS); err != nil || gotNS != tc.wantNS {
			t.Fatalf("lookup (%s, shared-subj-42) = (%q, %v), want %q", tc.provider, gotNS, err, tc.wantNS)
		}
	}

	// Duplicate (provider, provider_subject) must still fail on the exact composite index.
	for _, tc := range []struct{ provider, subject, ns string }{
		{"github", "424242", "dup-gh-42"},
		{"header", "424242", "dup-hdr-42"},
		{"github", "shared-subj-42", "dup-gh-sql-42"},
		{"header", "shared-subj-42", "dup-hdr-sql-42"},
	} {
		_, err := db.Exec(
			`INSERT INTO users (provider, provider_subject, namespace, role) VALUES ($1, $2, $3, 'user')`,
			tc.provider, tc.subject, tc.ns,
		)
		assertPGErrorCode(t, err, "23505", "users_provider_provider_subject_key")
	}
}

func TestPGSchemaHardening_ConcurrentCreateAccessRequestMapsToErrOpen(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(12)

	runStoreRace := func(t *testing.T, subject, login string, workers, wantTotalRows int) {
		t.Helper()
		type outcome struct {
			req AccessRequest
			err error
		}
		outcomes := make([]outcome, workers)
		var ready sync.WaitGroup
		var done sync.WaitGroup
		ready.Add(workers)
		done.Add(workers)
		start := make(chan struct{})

		for i := range workers {
			go func(idx int) {
				defer done.Done()
				ready.Done()
				<-start
				req, err := p.CreateAccessRequest("github", subject, login, "hi")
				outcomes[idx] = outcome{req: req, err: err}
			}(i)
		}
		ready.Wait()
		close(start)
		done.Wait()

		wins := 0
		var winner AccessRequest
		for i, o := range outcomes {
			if o.err == nil {
				wins++
				winner = o.req
				continue
			}
			label := fmt.Sprintf("subject=%s worker=%d", subject, i)
			assertNoPGError(t, label, o.err)
			if !errors.Is(o.err, ErrAccessRequestOpen) {
				t.Fatalf("%s err = %v, want ErrAccessRequestOpen", label, o.err)
			}
		}
		if wins != 1 {
			t.Fatalf("subject=%s winners = %d, want 1 (outcomes=%+v)", subject, wins, outcomes)
		}
		if winner.Login != "raceuser" {
			t.Fatalf("subject=%s winner.Login = %q, want %q", subject, winner.Login, "raceuser")
		}
		var storedLogin string
		if err := db.QueryRow(`SELECT login FROM access_requests WHERE id = $1`, winner.ID).Scan(&storedLogin); err != nil {
			t.Fatalf("read stored login: %v", err)
		}
		if storedLogin != "raceuser" {
			t.Fatalf("subject=%s stored login = %q, want %q", subject, storedLogin, "raceuser")
		}
		if pending := countRowsArgs(t, db,
			`SELECT count(*) FROM access_requests WHERE provider = 'github' AND subject = $1 AND status = 'pending'`,
			subject,
		); pending != 1 {
			t.Fatalf("subject=%s pending count = %d, want 1", subject, pending)
		}
		if total := countRowsArgs(t, db,
			`SELECT count(*) FROM access_requests WHERE provider = 'github' AND subject = $1`,
			subject,
		); total != wantTotalRows {
			t.Fatalf("subject=%s total count = %d, want %d", subject, total, wantTotalRows)
		}
	}

	t.Run("BrandNew", func(t *testing.T) {
		cases := []struct{ subject, login string }{
			{"subj-race", "RaceUser"},
			{"subj-race-1", "  RaceUser  "},
			{"subj-race-2", "\tRaceUser "},
		}
		for _, tc := range cases {
			runStoreRace(t, tc.subject, tc.login, 8, 1)
		}
	})

	t.Run("PostCooldownAfterDeclined", func(t *testing.T) {
		for round := range 3 {
			subj := fmt.Sprintf("subj-race-retry-%d", round)
			exec(
				`INSERT INTO access_requests (provider, subject, login, status, decided_at, decided_by)
				 VALUES ('github', $1, 'raceuser', 'declined', now() - interval '8 days', 'admin')`,
				subj,
			)
			login := "RaceUser"
			if round > 0 {
				login = "  RaceUser  "
			}
			runStoreRace(t, subj, login, 6, 2)
		}
	})

	t.Run("HTTPHandlerConcurrentPost", func(t *testing.T) {
		const secret = "wcs_access_race_secret_01"
		r := New(p)
		r.SetAdmin(p)
		r.SetAdminSecret(secret)
		r.SetNotifySender(nil)
		handler := r.Handler()

		runHTTPRace := func(subject string, workers int) {
			t.Helper()
			type httpOutcome struct {
				code int
				body string
			}
			outcomes := make([]httpOutcome, workers)
			var ready sync.WaitGroup
			var done sync.WaitGroup
			ready.Add(workers)
			done.Add(workers)
			start := make(chan struct{})
			payload := fmt.Sprintf(`{"provider":"github","subject":%q,"login":"  RaceUser  ","note":"hi"}`, subject)

			for i := range workers {
				go func(idx int) {
					defer done.Done()
					req := httptest.NewRequest(http.MethodPost, "/admin/access-requests", strings.NewReader(payload))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("X-Admin-Secret", secret)
					rr := httptest.NewRecorder()
					ready.Done()
					<-start
					handler.ServeHTTP(rr, req)
					outcomes[idx] = httpOutcome{code: rr.Code, body: rr.Body.String()}
				}(i)
			}
			ready.Wait()
			close(start)
			done.Wait()

			okCount, conflictCount := 0, 0
			for i, o := range outcomes {
				switch o.code {
				case http.StatusOK:
					okCount++
					var got AccessRequest
					if err := json.Unmarshal([]byte(o.body), &got); err != nil {
						t.Fatalf("subject=%s worker=%d decode 200 body %q: %v", subject, i, o.body, err)
					}
					if got.Login != "raceuser" || got.Status != accessPending {
						t.Fatalf("subject=%s worker=%d 200 response = %+v, want login=raceuser status=pending", subject, i, got)
					}
				case http.StatusConflict:
					conflictCount++
					if o.body != ErrAccessRequestOpen.Error() {
						t.Fatalf("subject=%s worker=%d 409 body = %q, want %q", subject, i, o.body, ErrAccessRequestOpen.Error())
					}
				default:
					t.Fatalf("subject=%s worker=%d status = %d (body=%q), want 200 or 409", subject, i, o.code, o.body)
				}
			}
			if okCount != 1 || conflictCount != workers-1 {
				t.Fatalf("subject=%s ok=%d conflict=%d, want 1 and %d (outcomes=%+v)",
					subject, okCount, conflictCount, workers-1, outcomes)
			}
			var storedLogin string
			if err := db.QueryRow(
				`SELECT login FROM access_requests WHERE provider = 'github' AND subject = $1 AND status = 'pending'`,
				subject,
			).Scan(&storedLogin); err != nil || storedLogin != "raceuser" {
				t.Fatalf("subject=%s stored pending login = (%q, %v), want raceuser", subject, storedLogin, err)
			}
		}

		runHTTPRace("subj-http-race-new", 8)
		exec(
			`INSERT INTO access_requests (provider, subject, login, status, decided_at, decided_by)
			 VALUES ('github', 'subj-http-race-retry', 'raceuser', 'declined', now() - interval '8 days', 'admin')`,
		)
		runHTTPRace("subj-http-race-retry", 6)
	})
}

func TestPGSchemaHardening_RemoveDeviceTransactionalAndCleansOrphans(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob")
	if _, err := p.FriendRequest("alice", "bob", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.FriendAccept("bob", "alice"); err != nil {
		t.Fatal(err)
	}

	fpAlice1 := transport.Fingerprint([]byte("alice-dev-1-cert"))
	fpAlice2 := transport.Fingerprint([]byte("alice-dev-2-cert"))
	fpBob1 := transport.Fingerprint([]byte("bob-dev-1-cert"))
	fpAliceOther := transport.Fingerprint([]byte("alice-dev-other-cert"))

	for _, d := range []struct{ ns, id, name, fp string }{
		{"alice", "dev-1", "Alice Dev 1", fpAlice1},
		{"alice", "dev-2", "Alice Dev 2", fpAlice2},
		{"bob", "dev-1", "Bob Dev 1", fpBob1},
	} {
		if created, err := p.RegisterDevice(d.ns, d.id, d.name, d.fp); err != nil || !created {
			t.Fatalf("RegisterDevice(%s/%s) = (%v, %v)", d.ns, d.id, created, err)
		}
	}

	// ACL rows: live grants on all three devices plus a historical revoked row on alice/dev-1.
	if _, err := p.GrantACL("alice", "dev-1", "bob", true); err != nil {
		t.Fatal(err)
	}
	exec(
		`INSERT INTO acl (owner_namespace, device, grantee_namespace, perms, revoked_at)
		 VALUES ('alice', 'dev-1', 'bob', 'read', now() - interval '1 day')`,
	)
	if _, err := p.GrantACL("alice", "dev-2", "bob", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GrantACL("bob", "dev-1", "alice", false); err != nil {
		t.Fatal(err)
	}

	// approval_phone has PRIMARY KEY (namespace) so each namespace holds one active designation.
	if _, err := p.SetApprovalPhone("alice", "dev-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.SetApprovalPhone("bob", "dev-1"); err != nil {
		t.Fatal(err)
	}

	// Seed device_notify, notify_health (plus relay-wide device=""), device_lark_approval, and audit.
	now := time.Date(2026, 8, 10, 9, 0, 0, 0, time.UTC)
	for _, pair := range [][2]string{{"alice", "dev-1"}, {"alice", "dev-2"}, {"bob", "dev-1"}} {
		ns, dev := pair[0], pair[1]
		if _, err := p.UpsertDeviceNotify(DeviceNotify{Namespace: ns, Device: dev, Enabled: true}); err != nil {
			t.Fatalf("UpsertDeviceNotify(%s/%s): %v", ns, dev, err)
		}
		if err := p.RecordNotifyHealth(NotifyHealth{
			Namespace: ns, Device: dev, AttemptedAt: now, Result: "failure",
			HTTPStatus: 502, Error: "upstream err", ConsecutiveFailures: 1,
		}); err != nil {
			t.Fatalf("RecordNotifyHealth(%s/%s): %v", ns, dev, err)
		}
		if _, err := p.UpsertLarkApproval(DeviceLarkApproval{
			Namespace: ns, Device: dev, ApprovalEnabled: true, PairingFromCard: true,
			NotifyEmail: ns + "@example.com",
		}); err != nil {
			t.Fatalf("UpsertLarkApproval(%s/%s): %v", ns, dev, err)
		}
		p.Audit(ns, dev, "dial")
	}
	if err := p.RecordNotifyHealth(NotifyHealth{
		Namespace: "alice", Device: relayNotifyHealthDevice, AttemptedAt: now,
		Result: "success", HTTPStatus: 200, ConsecutiveFailures: 0,
	}); err != nil {
		t.Fatalf("RecordNotifyHealth(alice/relay-wide): %v", err)
	}

	type tableSpec struct {
		name  string
		query string
	}
	deviceTables := []tableSpec{
		{"devices", `SELECT count(*) FROM devices WHERE owner_namespace = $1 AND device_id = $2`},
		{"acl", `SELECT count(*) FROM acl WHERE owner_namespace = $1 AND device = $2`},
		{"approval_phone", `SELECT count(*) FROM approval_phone WHERE namespace = $1 AND device = $2`},
		{"device_notify", `SELECT count(*) FROM device_notify WHERE namespace = $1 AND device = $2`},
		{"notify_health", `SELECT count(*) FROM notify_health WHERE namespace = $1 AND device = $2`},
		{"device_lark_approval", `SELECT count(*) FROM device_lark_approval WHERE namespace = $1 AND device = $2`},
	}
	assertCounts := func(label, ns, dev string, want map[string]int) {
		t.Helper()
		for _, spec := range deviceTables {
			expected, check := want[spec.name]
			if !check {
				continue
			}
			if got := countRowsArgs(t, db, spec.query, ns, dev); got != expected {
				t.Fatalf("%s: table %s rows for (%s, %s) = %d, want %d", label, spec.name, ns, dev, got, expected)
			}
		}
	}

	// Remove alice/dev-1 and verify all 6 device-scoped tables are cleaned.
	if err := p.RemoveDevice("alice", "dev-1"); err != nil {
		t.Fatalf("RemoveDevice(alice, dev-1): %v", err)
	}
	assertCounts("after remove alice/dev-1", "alice", "dev-1", map[string]int{
		"devices": 0, "acl": 0, "approval_phone": 0,
		"device_notify": 0, "notify_health": 0, "device_lark_approval": 0,
	})

	// Sibling device, other namespace's same-name device, relay-wide health, and audit survive intact.
	assertCounts("preserve alice/dev-2", "alice", "dev-2", map[string]int{
		"devices": 1, "acl": 1, "device_notify": 1, "notify_health": 1, "device_lark_approval": 1,
	})
	assertCounts("preserve bob/dev-1", "bob", "dev-1", map[string]int{
		"devices": 1, "acl": 1, "approval_phone": 1,
		"device_notify": 1, "notify_health": 1, "device_lark_approval": 1,
	})
	if got := countRowsArgs(t, db, `SELECT count(*) FROM notify_health WHERE namespace = 'alice' AND device = ''`); got != 1 {
		t.Fatalf("relay-wide notify_health row for alice = %d, want 1", got)
	}
	for _, pair := range [][2]string{{"alice", "dev-1"}, {"alice", "dev-2"}, {"bob", "dev-1"}} {
		if got := countRowsArgs(t, db, `SELECT count(*) FROM audit WHERE namespace = $1 AND device = $2`, pair[0], pair[1]); got != 1 {
			t.Fatalf("audit row for (%s, %s) = %d, want 1", pair[0], pair[1], got)
		}
	}

	// Designate alice/dev-2 as approval_phone; removing a third device must keep dev-2's designation.
	if _, err := p.SetApprovalPhone("alice", "dev-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.RegisterDevice("alice", "dev-other", "Alice Other", fpAliceOther); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveDevice("alice", "dev-other"); err != nil {
		t.Fatalf("RemoveDevice(alice, dev-other): %v", err)
	}
	if got := countRowsArgs(t, db, `SELECT count(*) FROM approval_phone WHERE namespace = 'alice' AND device = 'dev-2'`); got != 1 {
		t.Fatalf("removing non-designated device cleared alice/dev-2 approval_phone (count=%d)", got)
	}

	// Atomicity check: inject a BEFORE DELETE failure on every table one at a time.
	// Regardless of DELETE ordering, RemoveDevice must return a non-nil error and
	// roll back every preceding DELETE so alice/dev-2 stays intact in all 6 tables.
	exec(
		`CREATE FUNCTION fail_device_delete() RETURNS trigger LANGUAGE plpgsql AS $$
		 BEGIN
		     RAISE EXCEPTION 'injected delete failure on %', TG_TABLE_NAME
		         USING ERRCODE = 'P0001';
		 END;
		 $$`,
	)
	allOne := map[string]int{
		"devices": 1, "acl": 1, "approval_phone": 1,
		"device_notify": 1, "notify_health": 1, "device_lark_approval": 1,
	}
	for _, spec := range deviceTables {
		exec(fmt.Sprintf(
			`CREATE TRIGGER block_device_delete BEFORE DELETE ON %s FOR EACH ROW EXECUTE FUNCTION fail_device_delete()`,
			spec.name,
		))
		err := p.RemoveDevice("alice", "dev-2")
		if err == nil {
			t.Fatalf("RemoveDevice succeeded despite BEFORE DELETE exception on %s", spec.name)
		}
		assertCounts("rollback after failure on "+spec.name, "alice", "dev-2", allOne)
		exec(fmt.Sprintf(`DROP TRIGGER block_device_delete ON %s`, spec.name))
	}
	exec(`DROP FUNCTION fail_device_delete()`)

	// After dropping the trigger, retrying RemoveDevice succeeds and cleans all 6 tables.
	if err := p.RemoveDevice("alice", "dev-2"); err != nil {
		t.Fatalf("retry RemoveDevice(alice, dev-2): %v", err)
	}
	assertCounts("after retry alice/dev-2", "alice", "dev-2", map[string]int{
		"devices": 0, "acl": 0, "approval_phone": 0,
		"device_notify": 0, "notify_health": 0, "device_lark_approval": 0,
	})
	assertCounts("bob/dev-1 untouched after retry", "bob", "dev-1", allOne)
	if got := countRowsArgs(t, db, `SELECT count(*) FROM notify_health WHERE namespace = 'alice' AND device = ''`); got != 1 {
		t.Fatalf("relay-wide notify_health row lost on retry: count=%d", got)
	}
	if got := countRowsArgs(t, db, `SELECT count(*) FROM audit WHERE namespace = 'alice' AND device = 'dev-2'`); got != 1 {
		t.Fatalf("audit row for alice/dev-2 lost on retry: count=%d", got)
	}
}

func TestPGSchemaHardening_InvitesCaseInsensitiveUniqueAndDedupe(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	t.Run("CaseInsensitivePendingUniqueIndex", func(t *testing.T) {
		inv, err := p.CreateInvite("Alice")
		if err != nil {
			t.Fatalf("CreateInvite(Alice): %v", err)
		}
		if inv.GitHubLogin != "alice" {
			t.Fatalf("inv.GitHubLogin = %q, want %q", inv.GitHubLogin, "alice")
		}

		_, err = p.CreateInvite("alice")
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")

		// Raw SQL mixed/upper-case inserts must also violate the DB-level expression index.
		for _, variant := range []string{"ALICE", "AlIcE"} {
			_, err = db.Exec(`INSERT INTO invites (github_login) VALUES ($1)`, variant)
			assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")
		}

		// Multiple pending code-only invites (github_login IS NULL) must remain allowed.
		exec(`INSERT INTO invites (code_hash, invited_by) VALUES ($1, 'admin')`, HashToken("wanctl_invite_code_alpha"))
		exec(`INSERT INTO invites (code_hash, invited_by) VALUES ($1, 'admin')`, HashToken("wanctl_invite_code_beta"))

		// Consumed invite must allow creating a fresh pending invite with different casing.
		exec(`UPDATE invites SET used_at = now(), used_by_namespace = 'alice' WHERE id = $1`, inv.ID)
		exec(`INSERT INTO invites (github_login, used_at, used_by_namespace) VALUES ('ALICE', now() - interval '1 hour', 'alice')`)

		inv2, err := p.CreateInvite("Alice")
		if err != nil {
			t.Fatalf("CreateInvite(Alice) after consumption: %v", err)
		}
		if inv2.ID <= inv.ID || inv2.GitHubLogin != "alice" {
			t.Fatalf("inv2 = %+v, prev id=%d", inv2, inv.ID)
		}
		if pending := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'alice' AND used_at IS NULL`); pending != 1 {
			t.Fatalf("pending invites for alice = %d, want 1", pending)
		}
		if used := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'alice' AND used_at IS NOT NULL`); used != 2 {
			t.Fatalf("consumed invites for alice = %d, want 2", used)
		}
		_, err = db.Exec(`INSERT INTO invites (github_login) VALUES ('ALICE')`)
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")
	})

	t.Run("DecideAccessRequestDeduplicatesCaseInsensitively", func(t *testing.T) {
		// Direct store CreateAccessRequest + pre-existing lowercase invite.
		req1, err := p.CreateAccessRequest("github", "s1", "MixedCase", "")
		if err != nil {
			t.Fatalf("CreateAccessRequest(MixedCase): %v", err)
		}
		if _, err := p.CreateInvite("mixedcase"); err != nil {
			t.Fatalf("CreateInvite(mixedcase): %v", err)
		}
		decided1, ok, err := p.DecideAccessRequest(req1.ID, accessApproved, "admin")
		if err != nil || !ok || decided1.Status != accessApproved {
			t.Fatalf("DecideAccessRequest(s1) = (%+v, %v, %v)", decided1, ok, err)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'mixedcase' AND used_at IS NULL`); n != 1 {
			t.Fatalf("pending invites for mixedcase = %d, want 1", n)
		}

		// Legacy raw mixed-case access_requests.login vs lowercase pending invite
		// exercises ON CONFLICT (lower(github_login)) WHERE used_at IS NULL DO NOTHING directly.
		var req2ID int
		if err := db.QueryRow(
			`INSERT INTO access_requests (provider, subject, login, status)
			 VALUES ('github', 's2', 'LegacyMix', 'pending') RETURNING id`,
		).Scan(&req2ID); err != nil {
			t.Fatal(err)
		}
		if _, err := p.CreateInvite("legacymix"); err != nil {
			t.Fatal(err)
		}
		if decided2, ok, err := p.DecideAccessRequest(req2ID, accessApproved, "admin"); err != nil || !ok || decided2.Status != accessApproved {
			t.Fatalf("DecideAccessRequest(s2 legacy mixed-case) = (%+v, %v, %v)", decided2, ok, err)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'legacymix' AND used_at IS NULL`); n != 1 {
			t.Fatalf("pending invites for legacymix = %d, want 1", n)
		}

		// Pre-existing raw mixed-case pending invite vs lowercase access request.
		exec(`INSERT INTO invites (github_login) VALUES ('ReverseMix')`)
		req3, err := p.CreateAccessRequest("github", "s3", "reversemix", "")
		if err != nil {
			t.Fatal(err)
		}
		if decided3, ok, err := p.DecideAccessRequest(req3.ID, accessApproved, "admin"); err != nil || !ok || decided3.Status != accessApproved {
			t.Fatalf("DecideAccessRequest(s3 reverse mixed-case) = (%+v, %v, %v)", decided3, ok, err)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'reversemix' AND used_at IS NULL`); n != 1 {
			t.Fatalf("pending invites for reversemix = %d, want 1", n)
		}

		// Legacy raw mixed-case access request with no pre-existing invite creates one
		// invite that blocks subsequent lowercase CreateInvite via the expression index.
		var req4ID int
		if err := db.QueryRow(
			`INSERT INTO access_requests (provider, subject, login, status)
			 VALUES ('github', 's4', 'FreshMix', 'pending') RETURNING id`,
		).Scan(&req4ID); err != nil {
			t.Fatal(err)
		}
		if decided4, ok, err := p.DecideAccessRequest(req4ID, accessApproved, "admin"); err != nil || !ok || decided4.Status != accessApproved {
			t.Fatalf("DecideAccessRequest(s4 fresh mixed-case) = (%+v, %v, %v)", decided4, ok, err)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM invites WHERE lower(github_login) = 'freshmix' AND used_at IS NULL`); n != 1 {
			t.Fatalf("pending invites for freshmix = %d, want 1", n)
		}
		_, err = p.CreateInvite("freshmix")
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")
	})

	t.Run("Migration017UpgradePath", func(t *testing.T) {
		upgradeDB := deviceIDTestDB(t)
		pre017FS, has017 := migrationPrefixFS(t, 16)
		if !has017 {
			t.Fatal("expected migration version >= 17 in embedded migrationFiles")
		}
		if err := runMigrations(upgradeDB, pre017FS); err != nil {
			t.Fatalf("apply pre-017 migrations: %v", err)
		}

		uExec := func(q string, args ...any) {
			t.Helper()
			if _, err := upgradeDB.Exec(q, args...); err != nil {
				t.Fatalf("exec %q: %v", q, err)
			}
		}

		// Ensure the pre-017 schema faithfully mirrors historical production constraints
		// (case-sensitive invite index, legacy single-column users index, no docs FK).
		uExec(`DROP INDEX IF EXISTS invites_pending_github_login_key`)
		uExec(`CREATE UNIQUE INDEX invites_pending_github_login_key ON invites (github_login) WHERE used_at IS NULL`)
		uExec(`CREATE UNIQUE INDEX IF NOT EXISTS U&"users_fei\0073hu_open_id_key" ON users (provider_subject)`)
		uExec(`ALTER TABLE docs DROP CONSTRAINT IF EXISTS docs_group_id_fkey`)

		// Seed legacy user, mixed-case duplicate pending invites, consumed invite,
		// code-only invite, valid doc, orphaned doc, and ungrouped doc.
		uExec(`INSERT INTO users (provider, provider_subject, namespace, role) VALUES ('header', 'upgrade-shared-subj', 'upgrade-hdr', 'user')`)
		uExec(`INSERT INTO invites (github_login, invited_by) VALUES ('DupUser', 'admin-1'), ('dupuser', 'admin-2'), ('DUPUSER', 'admin-3')`)
		uExec(`INSERT INTO invites (github_login, invited_by, used_at, used_by_namespace) VALUES ('DupUser', 'admin-0', now() - interval '2 days', 'dupuser')`)
		uExec(`INSERT INTO invites (github_login, invited_by) VALUES ('SoloMix', 'admin-1')`)
		codeHash := HashToken("wanctl_upgrade_code_017")
		uExec(`INSERT INTO invites (code_hash, invited_by) VALUES ($1, 'admin-1')`, codeHash)

		var validGID int
		if err := upgradeDB.QueryRow(
			`INSERT INTO doc_groups (slug, title) VALUES ('valid-grp', 'Valid Group') RETURNING id`,
		).Scan(&validGID); err != nil {
			t.Fatal(err)
		}
		uExec(`INSERT INTO docs (group_id, slug, title, body) VALUES ($1, 'valid-doc', 'Valid', 'ok')`, validGID)
		uExec(`INSERT INTO docs (group_id, slug, title, body) VALUES (999999, 'orphan-doc', 'Orphan', 'unlinked')`)
		uExec(`INSERT INTO docs (group_id, slug, title, body) VALUES (NULL, 'null-doc', 'Null', 'standalone')`)

		// Upgrade to latest migrations (including 017) and confirm idempotency.
		if err := runMigrations(upgradeDB, migrationFiles); err != nil {
			t.Fatalf("upgrade through migration 017 failed: %v", err)
		}
		if err := runMigrations(upgradeDB, migrationFiles); err != nil {
			t.Fatalf("re-run migrations after 017 failed: %v", err)
		}

		// Duplicate pending invites deduplicated to 1 and normalized to lowercase.
		if n := countRowsArgs(t, upgradeDB, `SELECT count(*) FROM invites WHERE lower(github_login) = 'dupuser' AND used_at IS NULL`); n != 1 {
			t.Fatalf("post-017 pending dupuser invites = %d, want 1", n)
		}
		var dupLogin string
		if err := upgradeDB.QueryRow(
			`SELECT github_login FROM invites WHERE lower(github_login) = 'dupuser' AND used_at IS NULL`,
		).Scan(&dupLogin); err != nil || dupLogin != "dupuser" {
			t.Fatalf("post-017 surviving dupuser login = (%q, %v), want %q", dupLogin, err, "dupuser")
		}
		var soloLogin string
		if err := upgradeDB.QueryRow(
			`SELECT github_login FROM invites WHERE lower(github_login) = 'solomix' AND used_at IS NULL`,
		).Scan(&soloLogin); err != nil || soloLogin != "solomix" {
			t.Fatalf("post-017 solomix login = (%q, %v), want %q", soloLogin, err, "solomix")
		}
		if n := countRowsArgs(t, upgradeDB, `SELECT count(*) FROM invites WHERE lower(github_login) = 'dupuser' AND used_at IS NOT NULL`); n != 1 {
			t.Fatalf("post-017 consumed dupuser invite count = %d, want 1", n)
		}
		if n := countRowsArgs(t, upgradeDB, `SELECT count(*) FROM invites WHERE code_hash = $1 AND used_at IS NULL`, codeHash); n != 1 {
			t.Fatalf("post-017 code-only invite count = %d, want 1", n)
		}
		_, err := upgradeDB.Exec(`INSERT INTO invites (github_login) VALUES ('dUpUsEr')`)
		assertPGErrorCode(t, err, "23505", "invites_pending_github_login_key")

		// Orphaned docs.group_id is unlinked (NULL), valid doc stays linked, nothing deleted.
		if n := countRowsArgs(t, upgradeDB, `SELECT count(*) FROM docs`); n != 3 {
			t.Fatalf("post-017 docs count = %d, want 3 (orphan must be unlinked, not deleted)", n)
		}
		var orphanGID sql.NullInt32
		if err := upgradeDB.QueryRow(`SELECT group_id FROM docs WHERE slug = 'orphan-doc'`).Scan(&orphanGID); err != nil || orphanGID.Valid {
			t.Fatalf("post-017 orphan-doc group_id = (%+v, %v), want NULL", orphanGID, err)
		}
		var gotValidGID sql.NullInt32
		if err := upgradeDB.QueryRow(`SELECT group_id FROM docs WHERE slug = 'valid-doc'`).Scan(&gotValidGID); err != nil || !gotValidGID.Valid || int(gotValidGID.Int32) != validGID {
			t.Fatalf("post-017 valid-doc group_id = (%+v, %v), want %d", gotValidGID, err, validGID)
		}
		var nullGID sql.NullInt32
		if err := upgradeDB.QueryRow(`SELECT group_id FROM docs WHERE slug = 'null-doc'`).Scan(&nullGID); err != nil || nullGID.Valid {
			t.Fatalf("post-017 null-doc group_id = (%+v, %v), want NULL", nullGID, err)
		}
		_, err = upgradeDB.Exec(`INSERT INTO docs (group_id, slug, title, body) VALUES (888888, 'bad-after-017', 'Bad', 'x')`)
		assertPGErrorCode(t, err, "23503", "docs_group_id_fkey")

		// Legacy single-column unique index on users was dropped during upgrade.
		assertNoSingleColUniqueOnProviderSubject(t, upgradeDB)
		uExec(`INSERT INTO users (provider, provider_subject, namespace, role) VALUES ('github', 'upgrade-shared-subj', 'upgrade-gh', 'user')`)
	})
}

func TestPGSchemaHardening_DocsDeleteGroupFKAndConcurrency(t *testing.T) {
	p, db, _ := pgDeviceIDStore(t)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(12)

	assertZeroOrphans := func(t *testing.T, label string) {
		t.Helper()
		orphans := countRowsArgs(t, db,
			`SELECT COUNT(*)
			   FROM docs d
			  WHERE d.group_id IS NOT NULL
			    AND NOT EXISTS (SELECT 1 FROM doc_groups g WHERE g.id = d.group_id)`,
		)
		if orphans != 0 {
			t.Fatalf("%s: found %d orphaned docs row(s)", label, orphans)
		}
	}

	t.Run("ForeignKeyAndRestrictDelete", func(t *testing.T) {
		// Verify catalog metadata for docs_group_id_fkey (FOREIGN KEY ... ON DELETE RESTRICT).
		var contype, confdeltype, refTable string
		if err := db.QueryRow(
			`SELECT c.contype::text, c.confdeltype::text, ref.relname::text
			   FROM pg_constraint c
			   JOIN pg_class t ON t.oid = c.conrelid
			   JOIN pg_namespace n ON n.oid = t.relnamespace
			   JOIN pg_class ref ON ref.oid = c.confrelid
			  WHERE n.nspname = current_schema()
			    AND t.relname = 'docs'
			    AND c.conname = 'docs_group_id_fkey'`,
		).Scan(&contype, &confdeltype, &refTable); err != nil {
			t.Fatalf("lookup docs_group_id_fkey: %v", err)
		}
		if contype != "f" || confdeltype != "r" || refTable != "doc_groups" {
			t.Fatalf("docs_group_id_fkey = (type=%q, del=%q, ref=%q), want ('f', 'r', 'doc_groups')",
				contype, confdeltype, refTable)
		}

		// Inserting or updating docs with a nonexistent group_id fails with 23503.
		_, err := db.Exec(`INSERT INTO docs (group_id, slug, title, body) VALUES (999999, 'missing-group-doc', 'Bad', 'body')`)
		assertPGErrorCode(t, err, "23503", "docs_group_id_fkey")

		if _, err := db.Exec(`INSERT INTO docs (group_id, slug, title, body) VALUES (NULL, 'ungrouped-fk-doc', 'Ungrouped', 'body')`); err != nil {
			t.Fatalf("nullable group_id insert failed: %v", err)
		}
		_, err = db.Exec(`UPDATE docs SET group_id = 999999 WHERE slug = 'ungrouped-fk-doc'`)
		assertPGErrorCode(t, err, "23503", "docs_group_id_fkey")

		// Direct SQL DELETE FROM doc_groups while referenced fails with 23503 (ON DELETE RESTRICT).
		g, err := p.UpsertGroup(DocGroup{Slug: "fk-group", Title: "FK Group", Position: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.UpsertArticle(DocArticle{
			GroupID: g.ID, Slug: "fk-article", Title: "FK Article", Body: "body",
		}, "alice"); err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`DELETE FROM doc_groups WHERE id = $1`, g.ID)
		assertPGErrorCode(t, err, "23503", "docs_group_id_fkey")

		// Store DeleteGroup returns ErrDocsGroupHasArticles (never raw 23503).
		err = p.DeleteGroup(g.ID)
		assertNoPGError(t, "DeleteGroup(referenced)", err)
		if !errors.Is(err, ErrDocsGroupHasArticles) {
			t.Fatalf("DeleteGroup(referenced) = %v, want ErrDocsGroupHasArticles", err)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM doc_groups WHERE id = $1`, g.ID); n != 1 {
			t.Fatalf("referenced group deleted (count=%d)", n)
		}

		// Deleting the article unlocks DeleteGroup.
		if err := p.DeleteArticle("fk-article"); err != nil {
			t.Fatal(err)
		}
		if err := p.DeleteGroup(g.ID); err != nil {
			t.Fatalf("DeleteGroup(after article removed): %v", err)
		}
		if err := p.DeleteArticle("ungrouped-fk-doc"); err != nil {
			t.Fatal(err)
		}
		assertZeroOrphans(t, "ForeignKeyAndRestrictDelete")
	})

	t.Run("DeterministicTOCTOUMapsFKToErrDocsGroupHasArticles", func(t *testing.T) {
		g, err := p.UpsertGroup(DocGroup{Slug: "toctou-group", Title: "TOCTOU Group", Position: 1})
		if err != nil {
			t.Fatal(err)
		}

		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()

		var txPID int32
		if err := tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&txPID); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(
			`INSERT INTO docs (group_id, slug, title, body) VALUES ($1, 'toctou-article', 'TOCTOU', 'body')`,
			g.ID,
		); err != nil {
			t.Fatal(err)
		}

		// Start DeleteGroup while tx holds an uncommitted article referencing g.ID.
		// Any pre-check COUNT(*) sees 0; the DELETE / FOR UPDATE blocks on tx's FOR KEY SHARE lock.
		delErrCh := make(chan error, 1)
		go func() {
			delErrCh <- p.DeleteGroup(g.ID)
		}()

		var delErr error
		gotEarly := false
		deadline := time.NewTimer(250 * time.Millisecond)
		ticker := time.NewTicker(2 * time.Millisecond)
		defer deadline.Stop()
		defer ticker.Stop()

	waitLoop:
		for {
			select {
			case delErr = <-delErrCh:
				gotEarly = true
				break waitLoop
			case <-deadline.C:
				break waitLoop
			case <-ticker.C:
				var blocked bool
				if err := db.QueryRow(
					`SELECT EXISTS (
					   SELECT 1 FROM pg_locks
					    WHERE NOT granted
					      AND $1 = ANY(pg_blocking_pids(pid))
					 )`,
					txPID,
				).Scan(&blocked); err == nil && blocked {
					break waitLoop
				}
			}
		}

		commitErr := tx.Commit()
		if !gotEarly {
			delErr = <-delErrCh
		}
		if commitErr != nil {
			t.Fatalf("commit concurrent article tx: %v", commitErr)
		}

		assertZeroOrphans(t, "DeterministicTOCTOU")
		assertNoPGError(t, "DeleteGroup(TOCTOU)", delErr)
		if !errors.Is(delErr, ErrDocsGroupHasArticles) {
			t.Fatalf("DeleteGroup(TOCTOU) = %v, want ErrDocsGroupHasArticles", delErr)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM doc_groups WHERE id = $1`, g.ID); n != 1 {
			t.Fatalf("group %d missing after rejected TOCTOU delete (count=%d)", g.ID, n)
		}
		if n := countRowsArgs(t, db, `SELECT count(*) FROM docs WHERE group_id = $1 AND slug = 'toctou-article'`, g.ID); n != 1 {
			t.Fatalf("committed toctou-article count = %d, want 1", n)
		}
	})

	t.Run("ConcurrentDeleteGroupVsUpsertArticle", func(t *testing.T) {
		const (
			rounds  = 25
			writers = 2
		)
		for round := range rounds {
			g, err := p.UpsertGroup(DocGroup{
				Slug:     fmt.Sprintf("race-group-%d", round),
				Title:    fmt.Sprintf("Race Group %d", round),
				Position: round,
			})
			if err != nil {
				t.Fatalf("round %d UpsertGroup: %v", round, err)
			}

			var delErr error
			writeErrs := make([]error, writers)
			var ready sync.WaitGroup
			var done sync.WaitGroup
			ready.Add(1 + writers)
			done.Add(1 + writers)
			start := make(chan struct{})

			go func() {
				defer done.Done()
				ready.Done()
				<-start
				delErr = p.DeleteGroup(g.ID)
			}()
			for w := range writers {
				go func(idx int) {
					defer done.Done()
					art := DocArticle{
						GroupID:  g.ID,
						Slug:     fmt.Sprintf("race-article-%d-%d", round, idx),
						Title:    "Race Article",
						Body:     "concurrent body",
						Position: idx,
					}
					ready.Done()
					<-start
					_, writeErrs[idx] = p.UpsertArticle(art, "alice")
				}(w)
			}

			ready.Wait()
			close(start)
			done.Wait()

			assertZeroOrphans(t, fmt.Sprintf("round %d", round))

			succeededWrites := 0
			for w, wErr := range writeErrs {
				if wErr == nil {
					succeededWrites++
					continue
				}
				var pgErr *pgconn.PgError
				isFK := errors.As(wErr, &pgErr) && pgErr.Code == "23503" && pgErr.ConstraintName == "docs_group_id_fkey"
				if !isFK && !errors.Is(wErr, sql.ErrNoRows) {
					t.Fatalf("round %d writer %d unexpected error: %v", round, w, wErr)
				}
			}

			groupCount := countRowsArgs(t, db, `SELECT count(*) FROM doc_groups WHERE id = $1`, g.ID)
			docCount := countRowsArgs(t, db, `SELECT count(*) FROM docs WHERE group_id = $1`, g.ID)

			if delErr == nil {
				if succeededWrites != 0 || groupCount != 0 || docCount != 0 {
					t.Fatalf("round %d DeleteGroup succeeded with writes=%d groupCount=%d docCount=%d",
						round, succeededWrites, groupCount, docCount)
				}
				continue
			}

			assertNoPGError(t, fmt.Sprintf("round %d DeleteGroup", round), delErr)
			if !errors.Is(delErr, ErrDocsGroupHasArticles) {
				t.Fatalf("round %d DeleteGroup err = %v, want ErrDocsGroupHasArticles", round, delErr)
			}
			if groupCount != 1 || succeededWrites < 1 || docCount != succeededWrites {
				t.Fatalf("round %d DeleteGroup returned ErrDocsGroupHasArticles with groupCount=%d succeededWrites=%d docCount=%d",
					round, groupCount, succeededWrites, docCount)
			}
		}
	})
}

func TestPGSchemaHardening_Migration002SchemaScoped(t *testing.T) {
	dbA := deviceIDTestDB(t)
	only001FS, _ := migrationPrefixFS(t, 1)
	legacyCol := "fei" + "shu_open_id"

	// Schema A holds an unmigrated 001 users table that still has the legacy column.
	if err := runMigrations(dbA, only001FS); err != nil {
		t.Fatalf("apply 001 on schema A: %v", err)
	}
	if !hasTableColumn(t, dbA, "users", legacyCol) {
		t.Fatalf("expected schema A to have unmigrated column %q after 001", legacyCol)
	}
	if _, err := dbA.Exec(`INSERT INTO users (U&"fei\0073hu_open_id", namespace) VALUES ('subj-schema-a', 'ns-schema-a')`); err != nil {
		t.Fatalf("seed schema A legacy row: %v", err)
	}

	// Schema B already has users.provider_subject (no legacy column) before running 002.
	// If 002 fails to filter information_schema.columns by current_schema(), it sees
	// schema A's column and crashes trying to rename a nonexistent column in schema B.
	dbB := deviceIDTestDB(t)
	if err := runMigrations(dbB, only001FS); err != nil {
		t.Fatalf("apply 001 on schema B: %v", err)
	}
	if _, err := dbB.Exec(`ALTER TABLE users RENAME COLUMN U&"fei\0073hu_open_id" TO provider_subject`); err != nil {
		t.Fatalf("pre-rename schema B users column: %v", err)
	}
	if _, err := dbB.Exec(`INSERT INTO users (provider_subject, namespace) VALUES ('subj-schema-b', 'ns-schema-b')`); err != nil {
		t.Fatalf("seed schema B row: %v", err)
	}
	if err := runMigrations(dbB, migrationFiles); err != nil {
		t.Fatalf("migrate schema B while schema A holds unmigrated 001 table: %v", err)
	}
	if hasTableColumn(t, dbB, "users", legacyCol) || !hasTableColumn(t, dbB, "users", "provider_subject") {
		t.Fatalf("schema B users columns unexpected after migration")
	}
	var gotProvB, gotSubjB, gotRoleB string
	if err := dbB.QueryRow(
		`SELECT provider, provider_subject, role FROM users WHERE namespace = 'ns-schema-b'`,
	).Scan(&gotProvB, &gotSubjB, &gotRoleB); err != nil || gotProvB != "header" || gotSubjB != "subj-schema-b" || gotRoleB != "user" {
		t.Fatalf("schema B seeded row = (%q, %q, %q, %v), want (header, subj-schema-b, user, nil)",
			gotProvB, gotSubjB, gotRoleB, err)
	}

	// Schema A must remain untouched while schema B and a fresh schema C migrate.
	if !hasTableColumn(t, dbA, "users", legacyCol) || hasTableColumn(t, dbA, "users", "provider_subject") {
		t.Fatalf("migrating schema B altered schema A users columns")
	}
	dbC := deviceIDTestDB(t)
	if err := runMigrations(dbC, migrationFiles); err != nil {
		t.Fatalf("full fresh migration on schema C while schema A is unmigrated: %v", err)
	}
	if hasTableColumn(t, dbC, "users", legacyCol) || !hasTableColumn(t, dbC, "users", "provider_subject") {
		t.Fatalf("schema C users columns unexpected after full migration")
	}
	if !hasTableColumn(t, dbA, "users", legacyCol) {
		t.Fatalf("migrating schema C altered schema A users columns")
	}

	// Vice versa: with schemas B and C already migrated, migrating schema A must
	// still detect and rename schema A's own legacy column and preserve its row.
	if err := runMigrations(dbA, migrationFiles); err != nil {
		t.Fatalf("migrate schema A while schemas B and C are already migrated: %v", err)
	}
	if hasTableColumn(t, dbA, "users", legacyCol) || !hasTableColumn(t, dbA, "users", "provider_subject") {
		t.Fatalf("schema A failed to rename %q to provider_subject", legacyCol)
	}
	var gotProvA, gotSubjA, gotRoleA string
	if err := dbA.QueryRow(
		`SELECT provider, provider_subject, role FROM users WHERE namespace = 'ns-schema-a'`,
	).Scan(&gotProvA, &gotSubjA, &gotRoleA); err != nil || gotProvA != "header" || gotSubjA != "subj-schema-a" || gotRoleA != "user" {
		t.Fatalf("schema A migrated row = (%q, %q, %q, %v), want (header, subj-schema-a, user, nil)",
			gotProvA, gotSubjA, gotRoleA, err)
	}

	t.Run("RecordNotifyHealthInitialNormalization", func(t *testing.T) {
		p := &PGStore{db: dbC}
		t1 := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

		// Initial non-success row with ConsecutiveFailures: 0 normalizes to 1.
		if err := p.RecordNotifyHealth(NotifyHealth{
			Namespace: "alice", Device: "dev-err", AttemptedAt: t1,
			Result: "error", HTTPStatus: 500, Error: "boom", ConsecutiveFailures: 0,
		}); err != nil {
			t.Fatalf("initial error RecordNotifyHealth: %v", err)
		}
		gotErr, found, err := p.GetNotifyHealth("alice", "dev-err")
		if err != nil || !found || gotErr.Result != "error" || gotErr.ConsecutiveFailures != 1 {
			t.Fatalf("initial error health = (%+v, found=%v, err=%v), want ConsecutiveFailures=1", gotErr, found, err)
		}

		// Subsequent error increments cleanly from 1 to 2.
		if err := p.RecordNotifyHealth(NotifyHealth{
			Namespace: "alice", Device: "dev-err", AttemptedAt: t1.Add(time.Minute),
			Result: "error", HTTPStatus: 500, Error: "boom-2", ConsecutiveFailures: 0,
		}); err != nil {
			t.Fatalf("second error RecordNotifyHealth: %v", err)
		}
		gotErr2, found, err := p.GetNotifyHealth("alice", "dev-err")
		if err != nil || !found || gotErr2.ConsecutiveFailures != 2 {
			t.Fatalf("second error health = (%+v, found=%v, err=%v), want ConsecutiveFailures=2", gotErr2, found, err)
		}

		// Initial success row with non-zero ConsecutiveFailures: 5 normalizes to 0.
		if err := p.RecordNotifyHealth(NotifyHealth{
			Namespace: "alice", Device: "dev-ok", AttemptedAt: t1,
			Result: "success", HTTPStatus: 200, ConsecutiveFailures: 5,
		}); err != nil {
			t.Fatalf("initial success RecordNotifyHealth: %v", err)
		}
		gotOK, found, err := p.GetNotifyHealth("alice", "dev-ok")
		if err != nil || !found || gotOK.Result != "success" || gotOK.ConsecutiveFailures != 0 {
			t.Fatalf("initial success health = (%+v, found=%v, err=%v), want ConsecutiveFailures=0", gotOK, found, err)
		}
	})
}
