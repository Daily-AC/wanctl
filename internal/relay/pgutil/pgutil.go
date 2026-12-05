// Package pgutil provides generic database/sql row-scanning and transaction helpers.
package pgutil

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// RowScanner abstracts *sql.Row and *sql.Rows for typed row mapping.
type RowScanner interface {
	Scan(dest ...any) error
}

// SQLQuerier abstracts *sql.DB and *sql.Tx for query execution.
type SQLQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// SQLExecer abstracts *sql.DB and *sql.Tx for statements returning sql.Result.
type SQLExecer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// ScanRows executes query on q and collects all rows via scan.
func ScanRows[T any](q SQLQuerier, scan func(RowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return CollectRows(rows, scan)
}

// ScanRowsContext executes query with ctx on q and collects all rows via scan.
func ScanRowsContext[T any](ctx context.Context, q SQLQuerier, scan func(RowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return CollectRows(rows, scan)
}

// CollectRows iterates rows, maps each via scan, and returns a non-nil slice.
func CollectRows[T any](rows *sql.Rows, scan func(RowScanner) (T, error)) ([]T, error) {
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

// ScanString scans a single string column.
func ScanString(r RowScanner) (string, error) {
	var s string
	return s, r.Scan(&s)
}

// WithTx runs fn inside a transaction using context.Background.
func WithTx(db *sql.DB, fn func(*sql.Tx) error) error {
	return WithTxContext(context.Background(), db, fn)
}

// WithTxContext runs fn inside a transaction with ctx, rolling back on error.
func WithTxContext(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// WithTxValue runs fn inside a transaction and returns its value.
func WithTxValue[T any](db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	return WithTxValueContext(context.Background(), db, fn)
}

// WithTxValueContext runs fn inside a transaction with ctx and returns its value.
func WithTxValueContext[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error) {
	var zero T
	tx, err := db.BeginTx(ctx, nil)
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

// ExecAffected executes query and returns RowsAffected.
func ExecAffected(db SQLExecer, query string, args ...any) (int64, error) {
	res, err := db.Exec(query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// OptionalRow distinguishes sql.ErrNoRows (false, nil) from real errors.
func OptionalRow(err error) (bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// NullTimePtr converts sql.NullTime into a copied *time.Time or nil.
func NullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// NullTime converts sql.NullTime into time.Time or nil for JSON/SQL args.
func NullTime(t sql.NullTime) any {
	if t.Valid {
		return t.Time
	}
	return nil
}
