package relay

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
	"unicode"
	"unicode/utf8"

	"wanctl/internal/delegation"
	"wanctl/internal/protocol"
)

// Scoped command tokens: see docs/adr/0021-scoped-command-token.md.
const (
	ScopedDefaultDays = protocol.ScopedDefaultDays
	ScopedMaxDays     = protocol.ScopedMaxDays
	scopedMaxLive     = 50
	scopedMaxCommand  = 4096
	scopedMaxLabel    = 200
)

var (
	ErrScopedInvalid = errors.New("scoped_invalid")
	ErrScopedLimit   = errors.New("scoped_limit")
)

type ScopedToken = protocol.ScopedToken

// ScopedTokenStore is optional so static-token relays stay database-free.
type ScopedTokenStore interface {
	IssueScopedToken(namespace, device, command, label string, days int) (string, ScopedToken, error)
	ListScopedTokens(namespace string) ([]ScopedToken, error)
	RevokeScopedToken(namespace string, id int) (bool, error)
}

func validScopedCommand(command string) bool {
	if command == "" || len(command) > scopedMaxCommand || !utf8.ValidString(command) {
		return false
	}
	for _, r := range command {
		if unicode.IsControl(r) && r != '\t' {
			return false
		}
	}
	return true
}

func (p *PGStore) IssueScopedToken(namespace, device, command, label string, days int) (string, ScopedToken, error) {
	if days == 0 {
		days = ScopedDefaultDays
	}
	if days < 0 || days > ScopedMaxDays || !validScopedCommand(command) || len(label) > scopedMaxLabel || !cleanLabel(label) {
		return "", ScopedToken{}, ErrScopedInvalid
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id, err := p.ResolveDeviceTargetStrict(namespace, device)
	if err != nil {
		return "", ScopedToken{}, err
	}
	var raw string
	var info ScopedToken
	err = p.withTxContext(ctx, func(tx *sql.Tx) error {
		// Serialize per namespace so the live-token cap cannot be raced past.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "scoped-tokens:"+namespace); err != nil {
			return err
		}
		var fp string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(fingerprint,'') FROM devices
 WHERE owner_namespace=$1 AND device_id=$2 AND uses_device_id`, namespace, id).Scan(&fp)
		if errors.Is(err, sql.ErrNoRows) || err == nil && fp == "" {
			return ErrDeviceNotFound
		}
		if err != nil {
			return err
		}
		var live int
		if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM tokens
 WHERE namespace=$1 AND revoked_at IS NULL AND expires_at>now() AND EXISTS (SELECT 1 FROM scoped_tokens s WHERE s.token_id=tokens.id)`, namespace).Scan(&live); err != nil {
			return err
		}
		if live >= scopedMaxLive {
			return ErrScopedLimit
		}
		raw = delegation.ScopedTokenPrefix + randHex(20)
		expires := time.Now().Add(time.Duration(days) * 24 * time.Hour)
		var tokenID int
		if err = tx.QueryRowContext(ctx, `INSERT INTO tokens(namespace,kind,hash,label,expires_at) VALUES ($1,'delegated',$2,$3,$4) RETURNING id`,
			namespace, HashToken(raw), label, expires).Scan(&tokenID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO scoped_tokens(token_id,namespace,device_id,device_fp,command) VALUES ($1,$2,$3,$4,$5)`,
			tokenID, namespace, id, fp, command); err != nil {
			return err
		}
		info = ScopedToken{ID: tokenID, Label: label, Device: id, Command: command, CreatedAt: time.Now(), ExpiresAt: expires}
		return nil
	})
	if err != nil {
		return "", ScopedToken{}, err
	}
	return raw, info, nil
}

func (p *PGStore) ListScopedTokens(namespace string) ([]ScopedToken, error) {
	return scanRows(p.db, func(r rowScanner) (ScopedToken, error) {
		var t ScopedToken
		var revoked sql.NullTime
		err := r.Scan(&t.ID, &t.Label, &t.Device, &t.Command, &t.CreatedAt, &t.ExpiresAt, &revoked)
		t.RevokedAt = nullTimePtr(revoked)
		return t, err
	}, `SELECT t.id,COALESCE(t.label,''),s.device_id,s.command,t.created_at,t.expires_at,t.revoked_at
 FROM tokens t JOIN scoped_tokens s ON s.token_id=t.id WHERE t.namespace=$1 ORDER BY t.id DESC`, namespace)
}

func (p *PGStore) RevokeScopedToken(namespace string, id int) (bool, error) {
	n, err := execAffected(p.db, `UPDATE tokens SET revoked_at=now() WHERE id=$1 AND namespace=$2 AND revoked_at IS NULL AND EXISTS (SELECT 1 FROM scoped_tokens s WHERE s.token_id=tokens.id)`, id, namespace)
	return n == 1, err
}

// resolveScoped completes ResolveAccess for scoped tokens. Storing kind='delegated'
// ensures older relays fail closed instead of treating a scoped token as full access.
func (p *PGStore) resolveScoped(ctx context.Context, tokenID int, out delegation.Access) (delegation.Access, bool) {
	var deviceID, fp, command string
	err := p.db.QueryRowContext(ctx, `SELECT s.device_id,s.device_fp,s.command FROM scoped_tokens s
 JOIN devices d ON d.owner_namespace=s.namespace AND d.device_id=s.device_id AND d.uses_device_id AND d.fingerprint=s.device_fp
 WHERE s.token_id=$1 AND s.namespace=$2`, tokenID, out.Namespace).Scan(&deviceID, &fp, &command)
	if err != nil || out.ExpiresAt.IsZero() || command == "" {
		return delegation.Access{}, false
	}
	out.Delegated = true
	out.GrantID = "sc_" + strconv.Itoa(tokenID)
	out.Devices = []delegation.Device{{Namespace: out.Namespace, ID: deviceID, Fingerprint: fp}}
	out.ExecOnly = command
	return out, true
}
