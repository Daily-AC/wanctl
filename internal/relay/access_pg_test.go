package relay

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestPGAccessRequestLifecycleAndPartialUniqueIndex(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	empty, err := p.ListAccessRequests()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListAccessRequests(empty)", empty)

	if _, found, err := p.LatestAccessRequest("github", "100"); err != nil || found {
		t.Fatalf("absent LatestAccessRequest = (found=%v, err=%v)", found, err)
	}

	// File first pending request.
	req1, err := p.CreateAccessRequest("github", "100", "applicant-a", "need access")
	if err != nil {
		t.Fatalf("CreateAccessRequest: %v", err)
	}
	if req1.ID <= 0 || req1.Provider != "github" || req1.Subject != "100" || req1.Login != "applicant-a" ||
		req1.Note != "need access" || req1.Email != "" || req1.Status != accessPending ||
		req1.CreatedAt.IsZero() || req1.DecidedAt != nil || req1.DecidedBy != "" {
		t.Fatalf("unexpected created request: %+v", req1)
	}

	// Duplicate pending request is refused by accessRequestGate.
	if _, err := p.CreateAccessRequest("github", "100", "applicant-a", "duplicate"); !errors.Is(err, ErrAccessRequestOpen) {
		t.Fatalf("duplicate CreateAccessRequest err = %v, want ErrAccessRequestOpen", err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM access_requests WHERE provider='github' AND subject='100'`); n != 1 {
		t.Fatalf("row count after duplicate = %d, want 1", n)
	}

	// Direct SQL duplicate pending insert hits partial unique index access_requests_open_key.
	_, err = db.Exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '100', 'applicant-a', 'pending')`)
	assertPGErrorCode(t, err, "23505", "access_requests_open_key")

	// Direct SQL invalid status hits CHECK (status IN ('pending', 'approved', 'declined')).
	_, err = db.Exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '999', 'bad-status', 'denied')`)
	assertPGErrorCode(t, err, "23514", "")

	// Same subject under a different provider is independent.
	otherProv, err := p.CreateAccessRequest("header", "100", "applicant-h", "other provider")
	if err != nil || otherProv.ID == req1.ID {
		t.Fatalf("other provider CreateAccessRequest = (%+v, %v)", otherProv, err)
	}

	// Confirmed vs unconfirmed contact_emails lookup in accessRequestColumns.
	exec(`INSERT INTO contact_emails (provider, subject, address, confirmed_at) VALUES ('github', '100', 'unconfirmed@example.com', NULL)`)
	if latest, found, err := p.LatestAccessRequest("github", "100"); err != nil || !found || latest.Email != "" {
		t.Fatalf("unconfirmed contact email leaked: (%+v, %v, %v)", latest, found, err)
	}
	exec(`UPDATE contact_emails SET address = 'confirmed@example.com', confirmed_at = now() WHERE provider='github' AND subject='100'`)
	if latest, found, err := p.LatestAccessRequest("github", "100"); err != nil || !found || latest.Email != "confirmed@example.com" {
		t.Fatalf("confirmed contact email missing: (%+v, %v, %v)", latest, found, err)
	}

	// Decline does NOT create an invite, triggers 7-day cooldown, and after cooldown allows a new pending request.
	declined, ok, err := p.DecideAccessRequest(req1.ID, accessDeclined, "admin-ns")
	if err != nil || !ok || declined.Status != accessDeclined || declined.DecidedAt == nil || declined.DecidedBy != "admin-ns" {
		t.Fatalf("decline = (%+v, %v, %v)", declined, ok, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM invites WHERE github_login = 'applicant-a'`); n != 0 {
		t.Fatalf("declined request created %d invites, want 0", n)
	}
	if _, err := p.CreateAccessRequest("github", "100", "applicant-a", "too soon"); !errors.Is(err, ErrAccessRequestCooldown) {
		t.Fatalf("reapply inside cooldown err = %v, want ErrAccessRequestCooldown", err)
	}

	exec(`UPDATE access_requests SET decided_at = now() - interval '8 days' WHERE id = $1`, req1.ID)
	req2, err := p.CreateAccessRequest("github", "100", "applicant-a", "retry after cooldown")
	if err != nil || req2.ID <= req1.ID || req2.Status != accessPending || req2.Email != "confirmed@example.com" {
		t.Fatalf("reapply after cooldown = (%+v, %v)", req2, err)
	}
	if latest, found, err := p.LatestAccessRequest("github", "100"); err != nil || !found || latest.ID != req2.ID {
		t.Fatalf("LatestAccessRequest after reapply = (%+v, %v, %v)", latest, found, err)
	}

	// Approve settles the subject so CreateAccessRequest returns ErrAccessRequestSettled.
	approved, ok, err := p.DecideAccessRequest(req2.ID, accessApproved, "admin-ns")
	if err != nil || !ok || approved.Status != accessApproved || approved.DecidedAt == nil || approved.DecidedBy != "admin-ns" {
		t.Fatalf("approve = (%+v, %v, %v)", approved, ok, err)
	}
	if _, err := p.CreateAccessRequest("github", "100", "applicant-a", "after approve"); !errors.Is(err, ErrAccessRequestSettled) {
		t.Fatalf("reapply after approve err = %v, want ErrAccessRequestSettled", err)
	}

	// At the index level, access_requests_open_key is partial (WHERE status = 'pending'),
	// so historical approved/declined rows never block a new pending row for that pair.
	exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '101', 'hist', 'approved')`)
	exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '101', 'hist', 'declined')`)
	exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '101', 'hist', 'pending')`)
	_, err = db.Exec(`INSERT INTO access_requests (provider, subject, login, status) VALUES ('github', '101', 'hist', 'pending')`)
	assertPGErrorCode(t, err, "23505", "access_requests_open_key")
}

func TestPGAccessRequestApproveAtomicInviteAndEndToEndAdmission(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	// Bootstrap an existing admin so subsequent GitHub users require an invite.
	if ns, role, err := p.ResolveIdentity("github", "1", "root-admin", "Root", "portal"); err != nil || ns != "root-admin" || role != "admin" {
		t.Fatalf("bootstrap admin = (%q, %q, %v)", ns, role, err)
	}

	// Invalid decisions and unknown IDs fail cleanly without mutating pending rows.
	req, err := p.CreateAccessRequest("github", "201", "new-dev", "please let me in")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "pending", "denied", "APPROVED"} {
		if _, ok, err := p.DecideAccessRequest(req.ID, bad, "root-admin"); err == nil || ok {
			t.Fatalf("DecideAccessRequest(%q) = (ok=%v, err=%v), want error", bad, ok, err)
		}
	}
	if _, ok, err := p.DecideAccessRequest(999999, accessApproved, "root-admin"); err != nil || ok {
		t.Fatalf("unknown ID decide = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if _, _, err := p.ResolveIdentity("github", "201", "new-dev", "New Dev", "portal"); !errors.Is(err, ErrPendingInvite) {
		t.Fatalf("unapproved admission err = %v, want ErrPendingInvite", err)
	}

	// Approving atomically writes a pending invite row and unlocks ResolveIdentity.
	decided, ok, err := p.DecideAccessRequest(req.ID, accessApproved, "root-admin")
	if err != nil || !ok || decided.Status != accessApproved {
		t.Fatalf("approve new-dev = (%+v, %v, %v)", decided, ok, err)
	}
	var invitedBy sql.NullString
	if err := db.QueryRow(`SELECT invited_by FROM invites WHERE github_login = 'new-dev' AND used_at IS NULL`).Scan(&invitedBy); err != nil || !invitedBy.Valid || invitedBy.String != "root-admin" {
		t.Fatalf("atomic invite invited_by = (%+v, %v), want root-admin", invitedBy, err)
	}
	if ns, role, err := p.ResolveIdentity("github", "201", "new-dev", "New Dev", "portal"); err != nil || ns != "new-dev" || role != "user" {
		t.Fatalf("admitted new-dev = (%q, %q, %v), want (new-dev, user, nil)", ns, role, err)
	}

	// Re-deciding an already-approved request returns (false, nil) and preserves original verdict.
	origDecidedAt := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC)
	exec(`UPDATE access_requests SET decided_at = $1 WHERE id = $2`, origDecidedAt, req.ID)
	for _, decision := range []string{accessApproved, accessDeclined} {
		if _, ok, err := p.DecideAccessRequest(req.ID, decision, "other-admin"); err != nil || ok {
			t.Fatalf("re-decide approved (%s) = (ok=%v, err=%v), want (false, nil)", decision, ok, err)
		}
	}
	latest, found, err := p.LatestAccessRequest("github", "201")
	if err != nil || !found || latest.Status != accessApproved || latest.DecidedBy != "root-admin" || latest.DecidedAt == nil || !latest.DecidedAt.Equal(origDecidedAt) {
		t.Fatalf("approved row mutated by re-decide: %+v", latest)
	}

	// Re-deciding an already-declined request returns (false, nil) and does NOT mint an invite.
	decReq, err := p.CreateAccessRequest("github", "202", "declined-dev", "hi")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.DecideAccessRequest(decReq.ID, accessDeclined, "root-admin"); err != nil || !ok {
		t.Fatalf("decline decReq = (%v, %v)", ok, err)
	}
	if _, ok, err := p.DecideAccessRequest(decReq.ID, accessApproved, "root-admin"); err != nil || ok {
		t.Fatalf("approve after decline = (ok=%v, err=%v), want (false, nil)", ok, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM invites WHERE github_login = 'declined-dev'`); n != 0 {
		t.Fatalf("re-deciding declined request created %d invites", n)
	}

	// Empty decidedBy stores SQL NULL in invites.invited_by via NULLIF($2, '').
	blankByReq, err := p.CreateAccessRequest("github", "203", "blank-decider", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.DecideAccessRequest(blankByReq.ID, accessApproved, ""); err != nil || !ok {
		t.Fatalf("approve with empty decidedBy = (%v, %v)", ok, err)
	}
	var nullInviter sql.NullString
	if err := db.QueryRow(`SELECT invited_by FROM invites WHERE github_login = 'blank-decider'`).Scan(&nullInviter); err != nil || nullInviter.Valid {
		t.Fatalf("empty decidedBy stored %+v (err=%v), want NULL", nullInviter, err)
	}

	// Pre-existing pending invite is tolerated via ON CONFLICT (github_login) WHERE used_at IS NULL DO NOTHING.
	if _, err := p.CreateInvite("already-invited"); err != nil {
		t.Fatal(err)
	}
	dupInvReq, err := p.CreateAccessRequest("github", "204", "already-invited", "note")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.DecideAccessRequest(dupInvReq.ID, accessApproved, "root-admin"); err != nil || !ok {
		t.Fatalf("approve with pre-existing pending invite = (%v, %v)", ok, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM invites WHERE github_login = 'already-invited' AND used_at IS NULL`); n != 1 {
		t.Fatalf("pending invites for already-invited = %d, want 1", n)
	}

	// Pre-existing USED invite does not prevent inserting a new pending invite on approval.
	exec(`INSERT INTO invites (github_login, invited_by, used_at, used_by_namespace) VALUES ('returning-dev', 'root-admin', now() - interval '1 day', 'old-ns')`)
	retReq, err := p.CreateAccessRequest("github", "205", "returning-dev", "back again")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.DecideAccessRequest(retReq.ID, accessApproved, "root-admin"); err != nil || !ok {
		t.Fatalf("approve with historical used invite = (%v, %v)", ok, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM invites WHERE github_login = 'returning-dev' AND used_at IS NULL`); n != 1 {
		t.Fatalf("new pending invite missing for returning-dev: %d", n)
	}
}

func isOpenAccessRequestRejection(err error) bool {
	if errors.Is(err, ErrAccessRequestOpen) {
		return true
	}
	// Under READ COMMITTED, concurrent first-time or post-cooldown submits can
	// both pass SELECT ... FOR UPDATE before commit and collide on the partial
	// unique index access_requests_open_key.
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "access_requests_open_key"
}

func TestPGAccessRequestConcurrentCreateAndDecide(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)

	runConcurrentCreate := func(subject, login string, workers int) int {
		t.Helper()
		errs := make([]error, workers)
		ids := make([]int, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := range workers {
			go func(idx int) {
				defer wg.Done()
				<-start
				req, err := p.CreateAccessRequest("github", subject, login, "concurrent")
				errs[idx] = err
				ids[idx] = req.ID
			}(i)
		}
		close(start)
		wg.Wait()

		winnerID, wins := 0, 0
		for i, err := range errs {
			if err == nil {
				wins++
				winnerID = ids[i]
				continue
			}
			if !isOpenAccessRequestRejection(err) {
				t.Fatalf("subject %s worker %d unexpected error: %v", subject, i, err)
			}
		}
		if wins != 1 {
			t.Fatalf("subject %s concurrent creates won = %d, want 1 (errs=%v)", subject, wins, errs)
		}
		return winnerID
	}

	// Brand-new identity (zero existing rows): only one pending row may be created.
	winnerID := runConcurrentCreate("777", "racer", 8)
	if n := countRows(t, p, `SELECT count(*) FROM access_requests WHERE provider='github' AND subject='777' AND status='pending'`); n != 1 {
		t.Fatalf("pending rows for 777 = %d, want 1", n)
	}

	// Identity with a prior declined row past cooldown: still strictly one pending row.
	exec(`INSERT INTO access_requests (provider, subject, login, status, decided_at, decided_by)
	      VALUES ('github', '778', 'retry-racer', 'declined', now() - interval '8 days', 'admin')`)
	runConcurrentCreate("778", "retry-racer", 6)
	if n := countRows(t, p, `SELECT count(*) FROM access_requests WHERE provider='github' AND subject='778' AND status='pending'`); n != 1 {
		t.Fatalf("pending rows for 778 = %d, want 1", n)
	}
	if n := countRows(t, p, `SELECT count(*) FROM access_requests WHERE provider='github' AND subject='778'`); n != 2 {
		t.Fatalf("total rows for 778 = %d, want 2", n)
	}

	// Concurrent DecideAccessRequest on the same pending row: exactly one caller wins.
	const deciders = 6
	type decideRes struct {
		status string
		ok     bool
		err    error
	}
	res := make([]decideRes, deciders)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(deciders)
	for i := range deciders {
		decision := accessApproved
		if i%2 == 1 {
			decision = accessDeclined
		}
		go func(idx int, dec string) {
			defer wg.Done()
			<-start
			out, ok, err := p.DecideAccessRequest(winnerID, dec, "admin")
			res[idx] = decideRes{out.Status, ok, err}
		}(i, decision)
	}
	close(start)
	wg.Wait()

	wins := 0
	var winningStatus string
	for i, r := range res {
		if r.err != nil {
			t.Fatalf("decider %d err = %v", i, r.err)
		}
		if r.ok {
			wins++
			winningStatus = r.status
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent decide wins = %d, want 1 (%+v)", wins, res)
	}
	var dbStatus string
	if err := db.QueryRow(`SELECT status FROM access_requests WHERE id = $1`, winnerID).Scan(&dbStatus); err != nil || dbStatus != winningStatus {
		t.Fatalf("db status = (%q, %v), want %q", dbStatus, err, winningStatus)
	}
	wantInvites := 0
	if winningStatus == accessApproved {
		wantInvites = 1
	}
	if n := countRows(t, p, `SELECT count(*) FROM invites WHERE github_login = 'racer'`); n != wantInvites {
		t.Fatalf("invites for racer after winningStatus=%s: %d, want %d", winningStatus, n, wantInvites)
	}
}

func TestPGAccessRequestListOrderingAndListAdminNamespaces(t *testing.T) {
	p, _, exec := pgDeviceIDStore(t)

	r1, err := p.CreateAccessRequest("github", "301", "u1", "")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := p.CreateAccessRequest("github", "302", "u2", "")
	if err != nil {
		t.Fatal(err)
	}
	r3, err := p.CreateAccessRequest("github", "303", "u3", "")
	if err != nil {
		t.Fatal(err)
	}
	r4, err := p.CreateAccessRequest("github", "304", "u4", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := p.DecideAccessRequest(r1.ID, accessApproved, "admin"); err != nil || !ok {
		t.Fatalf("approve r1: %v %v", ok, err)
	}
	if _, ok, err := p.DecideAccessRequest(r3.ID, accessDeclined, "admin"); err != nil || !ok {
		t.Fatalf("decline r3: %v %v", ok, err)
	}

	list, err := p.ListAccessRequests()
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []int{r4.ID, r2.ID, r3.ID, r1.ID}
	if len(list) != len(wantOrder) {
		t.Fatalf("ListAccessRequests len = %d, want %d (%+v)", len(list), len(wantOrder), list)
	}
	for i, wantID := range wantOrder {
		if list[i].ID != wantID {
			t.Fatalf("list[%d].ID = %d, want %d (full=%+v)", i, list[i].ID, wantID, list)
		}
	}

	emptyAdmins, err := p.ListAdminNamespaces()
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListAdminNamespaces(empty)", emptyAdmins)

	exec(`INSERT INTO users (provider, provider_subject, namespace, role) VALUES
	      ('github', 'adm-zoe', 'zoe', 'admin'),
	      ('github', 'adm-alpha', 'alpha', 'admin'),
	      ('github', 'usr-mid', 'mid', 'user'),
	      ('github', 'adm-empty', '', 'admin')`)
	admins, err := p.ListAdminNamespaces()
	if err != nil {
		t.Fatal(err)
	}
	if len(admins) != 2 || admins[0] != "alpha" || admins[1] != "zoe" {
		t.Fatalf("ListAdminNamespaces = %v, want [alpha zoe]", admins)
	}
}
