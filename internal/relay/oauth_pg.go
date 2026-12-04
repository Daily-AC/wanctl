package relay

import (
	"database/sql"
	"encoding/json"
	"time"
)

// oauthRegisterLock serializes registrations so concurrent callers cannot race past maxUnused.
const oauthRegisterLock int64 = 0x77636f5f726567 // "wco_reg"

const oauthUnusedClient = `NOT EXISTS (SELECT 1 FROM oauth_refresh_tokens r WHERE r.client_id = c.id)`

func (p *PGStore) RegisterOAuthClient(c OAuthClient, maxUnused int, staleBefore time.Time, inFlight []string) (bool, error) {
	uris, err := json.Marshal(c.RedirectURIs)
	if err != nil {
		return false, err
	}
	if inFlight == nil {
		inFlight = []string{}
	}
	var stored bool
	err = p.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`SELECT pg_advisory_xact_lock($1)`, oauthRegisterLock); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`DELETE FROM oauth_clients c
			  WHERE c.created_at < $1 AND NOT (c.id = ANY($2)) AND `+oauthUnusedClient,
			staleBefore, inFlight); err != nil {
			return err
		}
		var unused int
		if err := tx.QueryRow(`SELECT count(*) FROM oauth_clients c WHERE ` + oauthUnusedClient).Scan(&unused); err != nil {
			return err
		}
		if unused >= maxUnused {
			return nil // commit stale-row cleanup without storing c
		}
		if _, err := tx.Exec(
			`INSERT INTO oauth_clients (id, secret_hash, name, redirect_uris, auth_method, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6)`,
			c.ID, c.SecretHash, c.Name, uris, c.AuthMethod, c.CreatedAt); err != nil {
			return err
		}
		stored = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return stored, nil
}

func (p *PGStore) OAuthClient(id string) (OAuthClient, bool, error) {
	var c OAuthClient
	var uris []byte
	found, err := optionalRow(p.db.QueryRow(
		`SELECT id, secret_hash, name, redirect_uris, auth_method, created_at
		   FROM oauth_clients WHERE id = $1`, id,
	).Scan(&c.ID, &c.SecretHash, &c.Name, &uris, &c.AuthMethod, &c.CreatedAt))
	if !found || err != nil {
		return OAuthClient{}, false, err
	}
	if err := json.Unmarshal(uris, &c.RedirectURIs); err != nil {
		return OAuthClient{}, false, err
	}
	return c, true, nil
}

func (p *PGStore) PutOAuthRefresh(t OAuthRefresh) error {
	_, err := p.db.Exec(
		`INSERT INTO oauth_refresh_tokens (hash, client_id, namespace, grant_envelope, expires_at)
		 VALUES ($1,$2,$3,$4,$5)`,
		t.Hash, t.ClientID, t.Namespace, t.Grant, t.ExpiresAt)
	return err
}

func (p *PGStore) OAuthRefresh(hash string) (OAuthRefresh, bool, error) {
	var t OAuthRefresh
	var revoked sql.NullTime
	found, err := optionalRow(p.db.QueryRow(
		`SELECT hash, client_id, namespace, grant_envelope, expires_at, revoked_at
		   FROM oauth_refresh_tokens WHERE hash = $1`, hash,
	).Scan(&t.Hash, &t.ClientID, &t.Namespace, &t.Grant, &t.ExpiresAt, &revoked))
	if !found || err != nil {
		return OAuthRefresh{}, false, err
	}
	if revoked.Valid {
		t.RevokedAt = revoked.Time
	}
	return t, true, nil
}

func (p *PGStore) RevokeOAuthRefresh(hash string) (bool, error) {
	n, err := execAffected(p.db,
		`UPDATE oauth_refresh_tokens SET revoked_at = now() WHERE hash = $1 AND revoked_at IS NULL`, hash)
	return n == 1, err
}

func (p *PGStore) RevokeRelayTokenHash(namespace, hash string) error {
	_, err := p.db.Exec(
		`UPDATE tokens SET revoked_at = now()
		   WHERE hash = $1 AND namespace = $2 AND revoked_at IS NULL`, hash, namespace)
	return err
}

func (p *PGStore) ExtendRelayTokenHash(namespace, hash string, until time.Time) (bool, error) {
	n, err := execAffected(p.db,
		`UPDATE tokens SET expires_at = $3
		   WHERE hash = $1 AND namespace = $2 AND kind = 'access' AND revoked_at IS NULL
		     AND (expires_at IS NULL OR expires_at > now())
		     AND `+namespaceEnabled("tokens.namespace"), hash, namespace, until)
	return n == 1, err
}
