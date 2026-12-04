package relay

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"wanctl/internal/protocol"
)

var (
	ErrNoSuchUser   = errors.New("no-such-user")
	ErrNoSuchFriend = errors.New("no-such-friend")
	ErrNotFriends   = errors.New("not-friends")
)

type Friend = protocol.Friend

type ReceivedShare = protocol.ReceivedShare

// SharedGrant is the compatibility value written to acl.perms (not read on dial;
// shares inherit the owner's use and vary only Manage).
const SharedGrant = "full"

func (p *PGStore) LookupUser(namespace string) (bool, error) {
	var exists bool
	err := p.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE namespace = $1)`, namespace).Scan(&exists)
	return exists, err
}

func (p *PGStore) IsFriend(a, b string) (bool, error) {
	if a == b {
		return false, nil
	}
	var exists bool
	err := p.db.QueryRow(
		`SELECT EXISTS (
		   SELECT 1 FROM friends
		    WHERE LEAST(requester_ns, addressee_ns) = LEAST($1::text, $2::text)
		      AND GREATEST(requester_ns, addressee_ns) = GREATEST($1::text, $2::text)
		      AND status = 'accepted'
		)`, a, b,
	).Scan(&exists)
	return exists, err
}

func validateFriendRequest(requester, addressee, reservedNS string) error {
	if err := guardNamespace(strings.TrimSpace(requester), reservedNS); err != nil {
		return err
	}
	if err := guardNamespace(strings.TrimSpace(addressee), reservedNS); err != nil {
		return err
	}
	if requester == addressee {
		return fmt.Errorf("%w: cannot add yourself", ErrNamespaceConflict)
	}
	return nil
}

func (p *PGStore) FriendRequest(requester, addressee, reservedNS string) (string, error) {
	requester = strings.TrimSpace(requester)
	addressee = strings.TrimSpace(addressee)
	if err := validateFriendRequest(requester, addressee, reservedNS); err != nil {
		return "", err
	}
	return withTxValue(p, func(tx *sql.Tx) (string, error) {
		if _, err := tx.Exec(
			`SELECT pg_advisory_xact_lock(hashtext(LEAST($1::text,$2::text) || '|' || GREATEST($1::text,$2::text)))`,
			requester, addressee,
		); err != nil {
			return "", err
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM users WHERE namespace = $1)`, addressee).Scan(&exists); err != nil {
			return "", err
		}
		if !exists {
			return "", ErrNoSuchUser
		}
		var existingRequester, existingAddressee, existingStatus string
		err := tx.QueryRow(
			`SELECT requester_ns, addressee_ns, status FROM friends
			  WHERE LEAST(requester_ns, addressee_ns) = LEAST($1::text, $2::text)
			    AND GREATEST(requester_ns, addressee_ns) = GREATEST($1::text, $2::text)
			  FOR UPDATE`, requester, addressee,
		).Scan(&existingRequester, &existingAddressee, &existingStatus)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			var status string
			err = tx.QueryRow(
				`INSERT INTO friends (requester_ns, addressee_ns) VALUES ($1,$2) RETURNING status`,
				requester, addressee,
			).Scan(&status)
			return status, err
		case err != nil:
			return "", err
		case existingStatus == "accepted" || existingRequester == requester:
			return existingStatus, nil
		case existingStatus == "pending" && existingAddressee == requester:
			_, err = tx.Exec(
				`UPDATE friends SET status = 'accepted', accepted_at = now()
				  WHERE requester_ns = $1 AND addressee_ns = $2 AND status = 'pending'`,
				existingRequester, existingAddressee,
			)
			return "accepted", err
		default:
			return "", fmt.Errorf("invalid friend status %q", existingStatus)
		}
	})
}

func execFriend(db sqlExecer, query string, args ...any) error {
	affected, err := execAffected(db, query, args...)
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNoSuchFriend
	}
	return nil
}

func (p *PGStore) FriendAccept(namespace, requester string) error {
	return execFriend(p.db,
		`UPDATE friends SET status = 'accepted', accepted_at = now()
		  WHERE addressee_ns = $1 AND requester_ns = $2 AND status = 'pending'`,
		namespace, requester,
	)
}

func (p *PGStore) FriendDecline(namespace, requester string) error {
	return execFriend(p.db,
		`DELETE FROM friends WHERE addressee_ns = $1 AND requester_ns = $2 AND status = 'pending'`,
		namespace, requester,
	)
}

func (p *PGStore) FriendRemove(namespace, other string) error {
	return p.withTx(func(tx *sql.Tx) error {
		if err := execFriend(tx,
			`DELETE FROM friends
			  WHERE LEAST(requester_ns, addressee_ns) = LEAST($1::text, $2::text)
			    AND GREATEST(requester_ns, addressee_ns) = GREATEST($1::text, $2::text)`,
			namespace, other,
		); err != nil {
			return err
		}
		_, err := tx.Exec(
			`UPDATE acl SET revoked_at = now()
			  WHERE revoked_at IS NULL
			    AND ((owner_namespace = $1 AND grantee_namespace = $2)
			      OR (owner_namespace = $2 AND grantee_namespace = $1))`,
			namespace, other,
		)
		return err
	})
}

func (p *PGStore) ListFriends(namespace string) ([]Friend, error) {
	return scanRows(p.db, func(r rowScanner) (Friend, error) {
		var friend Friend
		err := r.Scan(&friend.Namespace, &friend.Status, &friend.Direction, &friend.Since)
		return friend, err
	}, `SELECT CASE WHEN requester_ns = $1 THEN addressee_ns ELSE requester_ns END,
		        status,
		        CASE WHEN status = 'accepted' THEN ''
		             WHEN requester_ns = $1 THEN 'outgoing' ELSE 'incoming' END,
		        COALESCE(accepted_at, created_at)
		   FROM friends
		  WHERE requester_ns = $1 OR addressee_ns = $1
		  ORDER BY status, COALESCE(accepted_at, created_at), id`, namespace)
}

func (p *PGStore) ListReceivedACL(namespace string) ([]ReceivedShare, error) {
	return scanRows(p.db, func(r rowScanner) (ReceivedShare, error) {
		share := ReceivedShare{Perms: SharedGrant}
		err := r.Scan(&share.Device, &share.Owner, &share.Manage)
		return share, err
	}, `SELECT device, owner_namespace, manage FROM acl
		  WHERE grantee_namespace = $1 AND revoked_at IS NULL ORDER BY id DESC`, namespace)
}

func (p *PGStore) GrantACL(namespace, device, grantee string, manage bool) (int, error) {
	if namespace == grantee {
		return 0, ErrNotFriends
	}
	return withTxValue(p, func(tx *sql.Tx) (int, error) {
		var friendID int
		err := tx.QueryRow(
			`SELECT id FROM friends
			  WHERE LEAST(requester_ns, addressee_ns) = LEAST($1::text, $2::text)
			    AND GREATEST(requester_ns, addressee_ns) = GREATEST($1::text, $2::text)
			    AND status = 'accepted'
			  FOR SHARE`, namespace, grantee,
		).Scan(&friendID)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFriends
		}
		if err != nil {
			return 0, err
		}
		var id int
		err = tx.QueryRow(
			`INSERT INTO acl (owner_namespace, device, grantee_namespace, perms, manage)
			 VALUES ($1,$2,$3,$4,$5) RETURNING id`,
			namespace, device, grantee, SharedGrant, manage,
		).Scan(&id)
		return id, err
	})
}

func (p *PGStore) RevokeACLMatch(namespace string, id int, device, grantee string) (bool, error) {
	var affected int64
	var err error
	if id != 0 {
		affected, err = execAffected(p.db,
			`UPDATE acl SET revoked_at = now()
			  WHERE id = $1 AND owner_namespace = $2 AND revoked_at IS NULL`, id, namespace,
		)
	} else {
		affected, err = execAffected(p.db,
			`UPDATE acl SET revoked_at = now()
			  WHERE owner_namespace = $1 AND device = $2 AND grantee_namespace = $3 AND revoked_at IS NULL`,
			namespace, device, grantee,
		)
	}
	return affected > 0, err
}

// SetACLManage toggles management on live grants of one device to one grantee
// without revoking the share (which would force re-pairing).
func (p *PGStore) SetACLManage(namespace, device, grantee string, manage bool) (bool, error) {
	n, err := execAffected(p.db,
		`UPDATE acl SET manage = $4
		  WHERE owner_namespace = $1 AND device = $2
		    AND grantee_namespace = $3 AND revoked_at IS NULL`,
		namespace, device, grantee, manage,
	)
	return n > 0, err
}
