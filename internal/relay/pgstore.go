package relay

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"wanctl/internal/relay/contact"
	"wanctl/internal/relay/pgutil"
	"wanctl/internal/relay/upstream"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// PGStore is a Postgres-backed TokenStore + ACL checker + audit sink. Tokens are
// stored hashed (SHA-256 hex); the raw token never touches the database.
type PGStore struct {
	db *sql.DB
}

// OpenPG connects to Postgres via a pgx DSN (e.g. the injected DATABASE_URL).
func OpenPG(dsn string) (*PGStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if os.Getenv("WANCTL_AUTO_MIGRATE") == "0" {
		log.Printf("relay: automatic database migrations disabled by WANCTL_AUTO_MIGRATE=0")
	} else if err := runMigrations(db, migrationFiles); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate postgres: %w", err)
	}
	return &PGStore{db: db}, nil
}

// HashToken returns the canonical stored form of a raw token.
func HashToken(token string) string { return upstream.HashToken(token) }

// Resolve looks up a non-revoked, non-expired token of an account that is not
// disabled and returns its namespace.
func (p *PGStore) Resolve(token string) (string, bool) {
	var ns string
	err := p.db.QueryRow(
		`SELECT namespace FROM tokens
		   WHERE hash = $1 AND revoked_at IS NULL AND kind <> 'delegated'
		     AND (expires_at IS NULL OR expires_at > now())
		     AND `+namespaceEnabled("tokens.namespace"),
		HashToken(token),
	).Scan(&ns)
	if err != nil {
		return "", false
	}
	return ns, true
}

// ACLGrant reports a live cross-namespace grant; if two live rows exist for the
// same pair, the managing row wins.
func (p *PGStore) ACLGrant(callerNS, targetNS, device string) (Grant, bool) {
	var manage bool
	err := p.db.QueryRow(
		`SELECT manage FROM acl
		   WHERE owner_namespace = $1 AND device = $2
		     AND grantee_namespace = $3 AND revoked_at IS NULL
		   ORDER BY manage DESC
		   LIMIT 1`,
		targetNS, device, callerNS,
	).Scan(&manage)
	if err != nil {
		return Grant{}, false
	}
	return Grant{Manage: manage}, true
}

// Audit records a relay-side metadata event (best-effort; never blocks dials).
func (p *PGStore) Audit(namespace, device, event string) {
	_, _ = p.db.Exec(
		`INSERT INTO audit (namespace, device, event) VALUES ($1,$2,$3)`,
		namespace, device, event,
	)
}

// Close releases the connection pool.
func (p *PGStore) Close() error { return p.db.Close() }

type (
	rowScanner = pgutil.RowScanner
	sqlQuerier = pgutil.SQLQuerier
	sqlExecer  = pgutil.SQLExecer
)

func scanRows[T any](q sqlQuerier, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	return pgutil.ScanRows(q, scan, query, args...)
}
func scanRowsContext[T any](ctx context.Context, q sqlQuerier, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	return pgutil.ScanRowsContext(ctx, q, scan, query, args...)
}
func scanString(r rowScanner) (string, error)          { return pgutil.ScanString(r) }
func (p *PGStore) withTx(fn func(*sql.Tx) error) error { return pgutil.WithTx(p.db, fn) }
func (p *PGStore) withTxContext(ctx context.Context, fn func(*sql.Tx) error) error {
	return pgutil.WithTxContext(ctx, p.db, fn)
}
func withTxValue[T any](p *PGStore, fn func(*sql.Tx) (T, error)) (T, error) {
	return pgutil.WithTxValue(p.db, fn)
}
func withTxValueContext[T any](ctx context.Context, p *PGStore, fn func(*sql.Tx) (T, error)) (T, error) {
	return pgutil.WithTxValueContext(ctx, p.db, fn)
}
func execAffected(db sqlExecer, query string, args ...any) (int64, error) {
	return pgutil.ExecAffected(db, query, args...)
}
func optionalRow(err error) (bool, error)   { return pgutil.OptionalRow(err) }
func nullTimePtr(t sql.NullTime) *time.Time { return pgutil.NullTimePtr(t) }
func nullTime(t sql.NullTime) any           { return pgutil.NullTime(t) }

var _ ContactEmailAdminStore = (*PGStore)(nil)

// ListConfirmedContactEmails returns confirmed, valid, non-noreply contact
// addresses for enabled user accounts, deduplicated per (namespace, address).
func (p *PGStore) ListConfirmedContactEmails() ([]ConfirmedContactRecipient, error) {
	rows, err := scanRows(p.db, func(r rowScanner) (ConfirmedContactRecipient, error) {
		var rec ConfirmedContactRecipient
		err := r.Scan(&rec.Namespace, &rec.Provider, &rec.Subject, &rec.Name, &rec.Address)
		return rec, err
	}, `SELECT u.namespace, c.provider, c.subject, COALESCE(NULLIF(u.name, ''), u.namespace), c.address
	      FROM contact_emails c
	      JOIN users u
	        ON u.provider = c.provider
	       AND u.provider_subject = c.subject
	     WHERE c.confirmed_at IS NOT NULL
	       AND u.disabled_at IS NULL
	     ORDER BY u.namespace, c.address`)
	if err != nil {
		return nil, err
	}

	type dedupeKey struct {
		ns   string
		addr string
	}
	seen := make(map[dedupeKey]struct{}, len(rows))
	out := make([]ConfirmedContactRecipient, 0, len(rows))
	for _, rec := range rows {
		validAddr, err := contact.ValidateAddress(rec.Address)
		if err != nil {
			continue
		}
		rec.Address = validAddr
		key := dedupeKey{ns: rec.Namespace, addr: strings.ToLower(validAddr)}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, rec)
	}
	return out, nil
}
