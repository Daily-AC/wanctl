package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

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
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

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

// ACLGrant reports a live cross-namespace grant. Nothing stops the same pair
// from holding two live rows, so the managing one wins: the owner turned
// management on for this grantee and revoking is how they turn it off.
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

type rowScanner interface {
	Scan(dest ...any) error
}

type sqlQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type sqlExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func scanRows[T any](q sqlQuerier, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scan)
}

func scanRowsContext[T any](ctx context.Context, q sqlQuerier, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return collectRows(rows, scan)
}

func collectRows[T any](rows *sql.Rows, scan func(rowScanner) (T, error)) ([]T, error) {
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, rows.Close()
}

func scanString(r rowScanner) (string, error) {
	var s string
	return s, r.Scan(&s)
}

func (p *PGStore) withTx(fn func(*sql.Tx) error) error {
	return p.withTxContext(context.Background(), fn)
}

func (p *PGStore) withTxContext(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func withTxValue[T any](p *PGStore, fn func(*sql.Tx) (T, error)) (T, error) {
	return withTxValueContext(context.Background(), p, fn)
}

func withTxValueContext[T any](ctx context.Context, p *PGStore, fn func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	out, err := fn(tx)
	if err != nil {
		return zero, err
	}
	if err := tx.Commit(); err != nil {
		return zero, err
	}
	return out, nil
}

func execAffected(db sqlExecer, query string, args ...any) (int64, error) {
	res, err := db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func optionalRow(err error) (bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func nullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func nullTime(t sql.NullTime) any {
	if t.Valid {
		return t.Time
	}
	return nil
}
