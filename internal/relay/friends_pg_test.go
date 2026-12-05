package relay

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func seedPGUsers(t *testing.T, exec func(string, ...any), namespaces ...string) {
	t.Helper()
	for i, ns := range namespaces {
		exec(
			`INSERT INTO users (provider, provider_subject, namespace, name, role) VALUES ('header', $1, $2, $3, 'user')`,
			fmt.Sprintf("subj-%s-%d", ns, i), ns, ns,
		)
	}
}

func TestPGFriendsRequestAcceptDeclineAndConstraints(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob", "carol", "dave")

	// LookupUser is exact and case-sensitive.
	for _, tc := range []struct {
		ns   string
		want bool
	}{
		{"alice", true},
		{"Alice", false},
		{"ali", false},
		{"alice%", false},
		{"", false},
		{"ghost", false},
	} {
		got, err := p.LookupUser(tc.ns)
		if err != nil || got != tc.want {
			t.Fatalf("LookupUser(%q) = (%v, %v), want (%v, nil)", tc.ns, got, err, tc.want)
		}
	}

	empty, err := p.ListFriends("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListFriends(empty)", empty)

	// Self-friend, empty, built-in reserved ("portal"), and custom reservedNS rejections.
	for _, tc := range []struct {
		name, req, addr, reserved string
	}{
		{"self", "alice", "alice", ""},
		{"self trimmed", " alice ", "alice", ""},
		{"empty requester", "", "bob", ""},
		{"empty addressee", "alice", "   ", ""},
		{"portal requester", "portal", "bob", ""},
		{"portal addressee upper", "alice", "PORTAL", ""},
		{"custom reserved", "alice", "relay-sys", "RELAY-SYS"},
	} {
		if status, err := p.FriendRequest(tc.req, tc.addr, tc.reserved); !errors.Is(err, ErrNamespaceConflict) || status != "" {
			t.Fatalf("%s: got (%q, %v), want ErrNamespaceConflict", tc.name, status, err)
		}
	}
	if status, err := p.FriendRequest("alice", "ghost", "portal"); !errors.Is(err, ErrNoSuchUser) || status != "" {
		t.Fatalf("unknown addressee: got (%q, %v), want ErrNoSuchUser", status, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM friends`); n != 0 {
		t.Fatalf("rejected requests inserted %d rows", n)
	}

	// Normal request trims whitespace and starts pending without accepted_at.
	status, err := p.FriendRequest(" alice ", " bob ", "portal")
	if err != nil || status != "pending" {
		t.Fatalf("FriendRequest(alice->bob) = (%q, %v), want pending", status, err)
	}
	if ok, err := p.IsFriend("alice", "alice"); err != nil || ok {
		t.Fatalf("IsFriend(alice, alice) = (%v, %v), want false", ok, err)
	}
	for _, pair := range [][2]string{{"alice", "bob"}, {"bob", "alice"}} {
		if ok, err := p.IsFriend(pair[0], pair[1]); err != nil || ok {
			t.Fatalf("pending IsFriend(%s, %s) = (%v, %v), want false", pair[0], pair[1], ok, err)
		}
	}

	// Duplicate outgoing request is idempotent.
	if status, err := p.FriendRequest("alice", "bob", "portal"); err != nil || status != "pending" {
		t.Fatalf("duplicate pending FriendRequest = (%q, %v), want pending", status, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM friends`); n != 1 {
		t.Fatalf("friends rows after duplicate = %d, want 1", n)
	}

	aliceList, err := p.ListFriends("alice")
	if err != nil || len(aliceList) != 1 || aliceList[0].Namespace != "bob" || aliceList[0].Status != "pending" || aliceList[0].Direction != "outgoing" || aliceList[0].Since.IsZero() {
		t.Fatalf("alice pending list = %+v, err=%v", aliceList, err)
	}
	bobList, err := p.ListFriends("bob")
	if err != nil || len(bobList) != 1 || bobList[0].Namespace != "alice" || bobList[0].Status != "pending" || bobList[0].Direction != "incoming" {
		t.Fatalf("bob pending list = %+v, err=%v", bobList, err)
	}
	if carolList, err := p.ListFriends("carol"); err != nil || len(carolList) != 0 {
		t.Fatalf("carol isolated list = %+v, err=%v", carolList, err)
	}

	// Only addressee may accept or decline.
	if err := p.FriendAccept("alice", "bob"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("requester accept = %v, want ErrNoSuchFriend", err)
	}
	if err := p.FriendDecline("alice", "bob"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("requester decline = %v, want ErrNoSuchFriend", err)
	}

	// Push created_at backward so accepting visibly advances Since to accepted_at.
	oldCreated := time.Date(2025, 1, 10, 8, 0, 0, 0, time.UTC)
	exec(`UPDATE friends SET created_at = $1 WHERE requester_ns='alice' AND addressee_ns='bob'`, oldCreated)
	if err := p.FriendAccept("bob", "alice"); err != nil {
		t.Fatalf("FriendAccept(bob, alice): %v", err)
	}
	for _, pair := range [][2]string{{"alice", "bob"}, {"bob", "alice"}} {
		if ok, err := p.IsFriend(pair[0], pair[1]); err != nil || !ok {
			t.Fatalf("accepted IsFriend(%s, %s) = (%v, %v), want true", pair[0], pair[1], ok, err)
		}
	}
	aliceList, err = p.ListFriends("alice")
	if err != nil || len(aliceList) != 1 || aliceList[0].Status != "accepted" || aliceList[0].Direction != "" || !aliceList[0].Since.After(oldCreated) {
		t.Fatalf("alice accepted list = %+v, err=%v", aliceList, err)
	}

	// Accepting again or declining an accepted friendship fails without removing it.
	if err := p.FriendAccept("bob", "alice"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("re-accept = %v, want ErrNoSuchFriend", err)
	}
	if err := p.FriendDecline("bob", "alice"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("decline accepted = %v, want ErrNoSuchFriend", err)
	}
	if ok, err := p.IsFriend("alice", "bob"); err != nil || !ok {
		t.Fatalf("decline touched accepted friendship: ok=%v err=%v", ok, err)
	}
	// Requesting in either direction while already accepted is idempotent.
	for _, pair := range [][2]string{{"alice", "bob"}, {"bob", "alice"}} {
		if st, err := p.FriendRequest(pair[0], pair[1], ""); err != nil || st != "accepted" {
			t.Fatalf("re-request accepted (%s->%s) = (%q, %v)", pair[0], pair[1], st, err)
		}
	}

	// Decline deletes the pending row and permits a subsequent re-request.
	if st, err := p.FriendRequest("alice", "carol", ""); err != nil || st != "pending" {
		t.Fatalf("alice->carol = (%q, %v)", st, err)
	}
	if err := p.FriendDecline("carol", "alice"); err != nil {
		t.Fatalf("FriendDecline(carol, alice): %v", err)
	}
	if err := p.FriendDecline("carol", "alice"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("second decline = %v, want ErrNoSuchFriend", err)
	}
	if st, err := p.FriendRequest("alice", "carol", ""); err != nil || st != "pending" {
		t.Fatalf("re-request after decline = (%q, %v)", st, err)
	}

	// Reciprocal pending request auto-accepts in place with accepted_at set.
	if st, err := p.FriendRequest("carol", "dave", ""); err != nil || st != "pending" {
		t.Fatalf("carol->dave = (%q, %v)", st, err)
	}
	if st, err := p.FriendRequest("dave", "carol", ""); err != nil || st != "accepted" {
		t.Fatalf("reciprocal dave->carol = (%q, %v), want accepted", st, err)
	}
	var acceptedSet bool
	if err := db.QueryRow(`SELECT accepted_at IS NOT NULL FROM friends WHERE requester_ns='carol' AND addressee_ns='dave'`).Scan(&acceptedSet); err != nil || !acceptedSet {
		t.Fatalf("reciprocal accepted_at set = (%v, %v)", acceptedSet, err)
	}

	// Ordering of ListFriends: status ASC ('accepted' before 'pending'), then since ASC, then id ASC.
	if st, err := p.FriendRequest("dave", "alice", ""); err != nil || st != "pending" {
		t.Fatalf("dave->alice = (%q, %v)", st, err)
	}
	tieTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	exec(`UPDATE friends SET created_at = $1 WHERE (requester_ns='alice' AND addressee_ns='carol') OR (requester_ns='dave' AND addressee_ns='alice')`, tieTime)
	ordered, err := p.ListFriends("alice")
	if err != nil || len(ordered) != 3 {
		t.Fatalf("ordered ListFriends(alice) = %+v, err=%v", ordered, err)
	}
	if ordered[0].Namespace != "bob" || ordered[0].Status != "accepted" ||
		ordered[1].Namespace != "carol" || ordered[1].Direction != "outgoing" ||
		ordered[2].Namespace != "dave" || ordered[2].Direction != "incoming" {
		t.Fatalf("unexpected order: %+v", ordered)
	}

	// Direct PostgreSQL schema constraints: CHECK (requester_ns <> addressee_ns) and friends_pair_key.
	_, err = db.Exec(`INSERT INTO friends (requester_ns, addressee_ns) VALUES ('alice', 'alice')`)
	assertPGErrorCode(t, err, "23514", "")

	_, err = db.Exec(`INSERT INTO friends (requester_ns, addressee_ns) VALUES ('alice', 'bob')`)
	assertPGErrorCode(t, err, "23505", "friends_pair_key")

	_, err = db.Exec(`INSERT INTO friends (requester_ns, addressee_ns) VALUES ('bob', 'alice')`)
	assertPGErrorCode(t, err, "23505", "friends_pair_key")

	// Corrupted status row returns an error instead of silently accepting.
	exec(`UPDATE friends SET status = 'mystery' WHERE requester_ns='alice' AND addressee_ns='carol'`)
	if _, err := p.FriendRequest("carol", "alice", ""); err == nil {
		t.Fatal("expected error for invalid friend status row")
	}
}

func TestPGFriendsConcurrentReciprocalRequest(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	for i := range 3 {
		u := fmt.Sprintf("user-a-%d", i)
		v := fmt.Sprintf("user-b-%d", i)
		seedPGUsers(t, exec, u, v)

		type result struct {
			status string
			err    error
		}
		results := make([]result, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			st, err := p.FriendRequest(u, v, "")
			results[0] = result{st, err}
		}()
		go func() {
			defer wg.Done()
			<-start
			st, err := p.FriendRequest(v, u, "")
			results[1] = result{st, err}
		}()
		close(start)
		wg.Wait()

		pendingCount, acceptedCount := 0, 0
		for j, res := range results {
			if res.err != nil {
				t.Fatalf("pair %d goroutine %d failed under advisory lock: %v", i, j, res.err)
			}
			switch res.status {
			case "pending":
				pendingCount++
			case "accepted":
				acceptedCount++
			default:
				t.Fatalf("pair %d unexpected status %q", i, res.status)
			}
		}
		if pendingCount != 1 || acceptedCount != 1 {
			t.Fatalf("pair %d statuses = %+v, want one pending and one accepted", i, results)
		}
		var count int
		var status string
		var hasAcceptedAt bool
		if err := db.QueryRow(
			`SELECT count(*), min(status), bool_and(accepted_at IS NOT NULL) FROM friends
			  WHERE LEAST(requester_ns, addressee_ns) = LEAST($1::text, $2::text)
			    AND GREATEST(requester_ns, addressee_ns) = GREATEST($1::text, $2::text)`, u, v,
		).Scan(&count, &status, &hasAcceptedAt); err != nil || count != 1 || status != "accepted" || !hasAcceptedAt {
			t.Fatalf("pair %d row state: count=%d status=%q accepted_at=%v err=%v", i, count, status, hasAcceptedAt, err)
		}
	}
}

func TestPGFriendsRemoveCascadesACLBothDirections(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob", "carol", "dave")

	for _, pair := range [][2]string{{"alice", "bob"}, {"alice", "carol"}, {"bob", "carol"}} {
		if _, err := p.FriendRequest(pair[0], pair[1], ""); err != nil {
			t.Fatal(err)
		}
		if err := p.FriendAccept(pair[1], pair[0]); err != nil {
			t.Fatal(err)
		}
	}

	// Bidirectional live ACL grants between alice and bob.
	for _, g := range []struct {
		owner, dev, grantee string
		manage              bool
	}{
		{"alice", "dev-a1", "bob", false},
		{"alice", "dev-a2", "bob", true},
		{"bob", "dev-b1", "alice", true},
		{"bob", "dev-b2", "alice", false},
		// Unrelated shares involving carol must survive alice<->bob unfriend.
		{"alice", "dev-a1", "carol", true},
		{"carol", "dev-c1", "alice", false},
		{"bob", "dev-b1", "carol", false},
	} {
		if _, err := p.GrantACL(g.owner, g.dev, g.grantee, g.manage); err != nil {
			t.Fatalf("GrantACL(%+v): %v", g, err)
		}
	}

	// Already-revoked grant must keep its historical revoked_at timestamp.
	priorRevoked := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	exec(`INSERT INTO acl (owner_namespace, device, grantee_namespace, perms, manage, revoked_at)
	      VALUES ('alice', 'dev-old', 'bob', 'full', false, $1)`, priorRevoked)

	// Addressee (bob) initiates unfriend; both directions must be revoked atomically.
	if err := p.FriendRemove("bob", "alice"); err != nil {
		t.Fatalf("FriendRemove(bob, alice): %v", err)
	}
	if ok, err := p.IsFriend("alice", "bob"); err != nil || ok {
		t.Fatalf("still friends after remove: ok=%v err=%v", ok, err)
	}
	for _, check := range [][3]string{
		{"bob", "alice", "dev-a1"},
		{"bob", "alice", "dev-a2"},
		{"alice", "bob", "dev-b1"},
		{"alice", "bob", "dev-b2"},
	} {
		if _, ok := p.ACLGrant(check[0], check[1], check[2]); ok {
			t.Fatalf("ACL survived unfriend: caller=%s owner=%s dev=%s", check[0], check[1], check[2])
		}
	}

	bobReceived, err := p.ListReceivedACL("bob")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListReceivedACL(bob) after unfriend", bobReceived)

	aliceReceived, err := p.ListReceivedACL("alice")
	if err != nil || len(aliceReceived) != 1 || aliceReceived[0].Owner != "carol" || aliceReceived[0].Device != "dev-c1" {
		t.Fatalf("alice received after unfriend = %+v, err=%v", aliceReceived, err)
	}

	// Historical revoked_at was not overwritten.
	var gotRevoked time.Time
	if err := db.QueryRow(`SELECT revoked_at FROM acl WHERE owner_namespace='alice' AND device='dev-old' AND grantee_namespace='bob'`).Scan(&gotRevoked); err != nil {
		t.Fatal(err)
	}
	if !gotRevoked.Equal(priorRevoked) {
		t.Fatalf("prior revoked_at overwritten: got %v, want %v", gotRevoked, priorRevoked)
	}

	// Carol's shares are untouched.
	for _, check := range []struct {
		caller, owner, dev string
		manage             bool
	}{
		{"carol", "alice", "dev-a1", true},
		{"alice", "carol", "dev-c1", false},
		{"carol", "bob", "dev-b1", false},
	} {
		grant, ok := p.ACLGrant(check.caller, check.owner, check.dev)
		if !ok || grant.Manage != check.manage {
			t.Fatalf("unrelated grant affected (%+v): got (%+v, %v)", check, grant, ok)
		}
	}

	// Removing a nonexistent relationship returns ErrNoSuchFriend and does NOT touch ACL rows.
	exec(`INSERT INTO acl (owner_namespace, device, grantee_namespace, perms, manage)
	      VALUES ('alice', 'dev-orphan', 'bob', 'full', false)`)
	if err := p.FriendRemove("alice", "bob"); !errors.Is(err, ErrNoSuchFriend) {
		t.Fatalf("remove nonexistent friendship = %v, want ErrNoSuchFriend", err)
	}
	if _, ok := p.ACLGrant("bob", "alice", "dev-orphan"); !ok {
		t.Fatal("failed FriendRemove still revoked ACL row")
	}

	// Requester cancelling a pending outgoing request via FriendRemove removes the row.
	if _, err := p.FriendRequest("alice", "dave", ""); err != nil {
		t.Fatal(err)
	}
	if err := p.FriendRemove("alice", "dave"); err != nil {
		t.Fatalf("cancel pending via FriendRemove: %v", err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM friends WHERE requester_ns='alice' AND addressee_ns='dave'`); n != 0 {
		t.Fatalf("pending row remained after FriendRemove: %d", n)
	}
}

func TestPGFriendsACLLifecycleAndManagePrecedence(t *testing.T) {
	p, db, exec := pgDeviceIDStore(t)
	seedPGUsers(t, exec, "alice", "bob", "carol")

	emptyOwned, err := p.ListACL("alice")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListACL(empty)", emptyOwned)

	emptyRecv, err := p.ListReceivedACL("bob")
	if err != nil {
		t.Fatal(err)
	}
	assertEmptyJSONArray(t, "ListReceivedACL(empty)", emptyRecv)

	// Self-grant, non-friend, and pending-only friend are all rejected with ErrNotFriends.
	if id, err := p.GrantACL("alice", "dev-1", "alice", true); !errors.Is(err, ErrNotFriends) || id != 0 {
		t.Fatalf("self GrantACL = (%d, %v), want ErrNotFriends", id, err)
	}
	if id, err := p.GrantACL("alice", "dev-1", "bob", false); !errors.Is(err, ErrNotFriends) || id != 0 {
		t.Fatalf("non-friend GrantACL = (%d, %v), want ErrNotFriends", id, err)
	}
	if _, err := p.FriendRequest("alice", "bob", ""); err != nil {
		t.Fatal(err)
	}
	if id, err := p.GrantACL("alice", "dev-1", "bob", false); !errors.Is(err, ErrNotFriends) || id != 0 {
		t.Fatalf("pending-friend GrantACL = (%d, %v), want ErrNotFriends", id, err)
	}
	if n := countRows(t, p, `SELECT count(*) FROM acl`); n != 0 {
		t.Fatalf("refused GrantACL left %d rows", n)
	}

	if err := p.FriendAccept("bob", "alice"); err != nil {
		t.Fatal(err)
	}

	// Both requester and addressee can grant once accepted.
	id1, err := p.GrantACL("alice", "dev-1", "bob", false)
	if err != nil || id1 <= 0 {
		t.Fatalf("GrantACL(alice->bob dev-1) = (%d, %v)", id1, err)
	}
	if err := p.AddACL("bob", "dev-b", "alice", true); err != nil {
		t.Fatalf("AddACL(bob->alice dev-b): %v", err)
	}
	var perms string
	if err := db.QueryRow(`SELECT perms FROM acl WHERE id = $1`, id1).Scan(&perms); err != nil || perms != SharedGrant {
		t.Fatalf("stored perms = (%q, %v), want %q", perms, err, SharedGrant)
	}

	// Multiple live grants for the same pair: ACLGrant picks manage=true (ORDER BY manage DESC LIMIT 1).
	if _, err := p.GrantACL("alice", "dev-dup", "bob", false); err != nil {
		t.Fatal(err)
	}
	if _, err := p.GrantACL("alice", "dev-dup", "bob", true); err != nil {
		t.Fatal(err)
	}
	if g, ok := p.ACLGrant("bob", "alice", "dev-dup"); !ok || !g.Manage {
		t.Fatalf("ACLGrant with mixed duplicate live rows = (%+v, %v), want Manage=true", g, ok)
	}

	// SetACLManage updates all live rows for that (owner, device, grantee) without revoking.
	if changed, err := p.SetACLManage("bob", "dev-dup", "alice", false); err != nil || changed {
		t.Fatalf("wrong-owner SetACLManage = (%v, %v), want false", changed, err)
	}
	if changed, err := p.SetACLManage("alice", "dev-dup", "bob", false); err != nil || !changed {
		t.Fatalf("SetACLManage(false) = (%v, %v), want true", changed, err)
	}
	if g, ok := p.ACLGrant("bob", "alice", "dev-dup"); !ok || g.Manage {
		t.Fatalf("ACLGrant after demoting duplicate rows = (%+v, %v), want Manage=false", g, ok)
	}
	if changed, err := p.SetACLManage("alice", "dev-dup", "bob", true); err != nil || !changed {
		t.Fatalf("SetACLManage(true) = (%v, %v), want true", changed, err)
	}
	if g, ok := p.ACLGrant("bob", "alice", "dev-dup"); !ok || !g.Manage {
		t.Fatalf("ACLGrant after promoting = (%+v, %v), want Manage=true", g, ok)
	}

	// RevokeACLMatch by (device, grantee) revokes all matching live duplicate rows at once.
	if revoked, err := p.RevokeACLMatch("alice", 0, "dev-dup", "bob"); err != nil || !revoked {
		t.Fatalf("RevokeACLMatch by tuple = (%v, %v), want true", revoked, err)
	}
	if revoked, err := p.RevokeACLMatch("alice", 0, "dev-dup", "bob"); err != nil || revoked {
		t.Fatalf("second RevokeACLMatch by tuple = (%v, %v), want false", revoked, err)
	}
	if _, ok := p.ACLGrant("bob", "alice", "dev-dup"); ok {
		t.Fatal("duplicate grant stayed live after tuple revoke")
	}
	// SetACLManage ignores already-revoked rows.
	if changed, err := p.SetACLManage("alice", "dev-dup", "bob", false); err != nil || changed {
		t.Fatalf("SetACLManage on revoked rows = (%v, %v), want false", changed, err)
	}

	// RevokeACLMatch by ID enforces owner_namespace and ordering of ListACL / ListReceivedACL (id DESC).
	id2, err := p.GrantACL("alice", "dev-2", "bob", true)
	if err != nil || id2 <= id1 {
		t.Fatalf("GrantACL(dev-2) = (%d, %v)", id2, err)
	}
	owned, err := p.ListACL("alice")
	if err != nil || len(owned) != 2 || owned[0]["id"] != id2 || owned[1]["id"] != id1 || owned[0]["perms"] != SharedGrant || owned[0]["manage"] != true {
		t.Fatalf("ListACL(alice) = %+v, err=%v", owned, err)
	}
	recv, err := p.ListReceivedACL("bob")
	if err != nil || len(recv) != 2 || recv[0].Device != "dev-2" || !recv[0].Manage || recv[0].Perms != SharedGrant || recv[1].Device != "dev-1" {
		t.Fatalf("ListReceivedACL(bob) = %+v, err=%v", recv, err)
	}

	if revoked, err := p.RevokeACLMatch("bob", id1, "", ""); err != nil || revoked {
		t.Fatalf("wrong-owner RevokeACLMatch by ID = (%v, %v), want false", revoked, err)
	}
	if revoked, err := p.RevokeACLMatch("alice", id1, "", ""); err != nil || !revoked {
		t.Fatalf("owner RevokeACLMatch by ID = (%v, %v), want true", revoked, err)
	}
	if revoked, err := p.RevokeACLMatch("alice", id1, "", ""); err != nil || revoked {
		t.Fatalf("repeat RevokeACLMatch by ID = (%v, %v), want false", revoked, err)
	}
	if _, ok := p.ACLGrant("bob", "alice", "dev-1"); ok {
		t.Fatal("id1 still live after revoke")
	}
	if g, ok := p.ACLGrant("bob", "alice", "dev-2"); !ok || !g.Manage {
		t.Fatalf("sibling id2 affected by id1 revoke: (%+v, %v)", g, ok)
	}

	// RevokeACL scopes to owner_namespace as well.
	if err := p.RevokeACL("bob", id2); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.ACLGrant("bob", "alice", "dev-2"); !ok {
		t.Fatal("wrong-owner RevokeACL revoked alice's grant")
	}
	if err := p.RevokeACL("alice", id2); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.ACLGrant("bob", "alice", "dev-2"); ok {
		t.Fatal("RevokeACL failed to revoke id2")
	}
}
