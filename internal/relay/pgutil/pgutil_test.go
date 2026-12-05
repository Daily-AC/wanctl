package pgutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
	"time"
)

type stubState struct {
	rows      [][]driver.Value
	affected  int64
	commits   int
	rollbacks int
	commitErr error
	queryErr  error
	execErr   error
}

type stubConnector struct{ st *stubState }

func (c stubConnector) Connect(context.Context) (driver.Conn, error) { return &stubConn{st: c.st}, nil }
func (c stubConnector) Driver() driver.Driver                        { return nil }

type stubConn struct{ st *stubState }

func (c *stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *stubConn) Close() error                        { return nil }
func (c *stubConn) Begin() (driver.Tx, error)           { return &stubTx{st: c.st}, nil }
func (c *stubConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.st.queryErr != nil {
		return nil, c.st.queryErr
	}
	return &stubRows{data: c.st.rows}, nil
}
func (c *stubConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	if c.st.execErr != nil {
		return nil, c.st.execErr
	}
	return driver.RowsAffected(c.st.affected), nil
}

type stubTx struct{ st *stubState }

func (t *stubTx) Commit() error {
	if t.st.commitErr != nil {
		return t.st.commitErr
	}
	t.st.commits++
	return nil
}
func (t *stubTx) Rollback() error { t.st.rollbacks++; return nil }

type stubRows struct {
	data [][]driver.Value
	idx  int
}

func (r *stubRows) Columns() []string { return []string{"v"} }
func (r *stubRows) Close() error      { return nil }
func (r *stubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestScanRowsAndExecAffected(t *testing.T) {
	st := &stubState{rows: [][]driver.Value{{"alpha"}, {"beta"}}, affected: 3}
	db := sql.OpenDB(stubConnector{st: st})
	defer db.Close()

	got, err := ScanRows(db, ScanString, "SELECT v")
	if err != nil || len(got) != 2 || got[0] != "alpha" || got[1] != "beta" {
		t.Fatalf("ScanRows = %v, %v", got, err)
	}
	st.rows = nil
	empty, err := ScanRowsContext(t.Context(), db, ScanString, "SELECT v")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty ScanRowsContext = %#v, %v", empty, err)
	}
	n, err := ExecAffected(db, "UPDATE t")
	if err != nil || n != 3 {
		t.Fatalf("ExecAffected = %d, %v", n, err)
	}
}

func TestWithTxHelpers(t *testing.T) {
	st := &stubState{}
	db := sql.OpenDB(stubConnector{st: st})
	defer db.Close()

	if err := WithTx(db, func(*sql.Tx) error { return nil }); err != nil || st.commits != 1 {
		t.Fatalf("WithTx commit: err=%v commits=%d", err, st.commits)
	}
	boom := errors.New("boom")
	if err := WithTx(db, func(*sql.Tx) error { return boom }); !errors.Is(err, boom) || st.rollbacks != 1 {
		t.Fatalf("WithTx rollback: err=%v rollbacks=%d", err, st.rollbacks)
	}
	v, err := WithTxValue(db, func(*sql.Tx) (int, error) { return 42, nil })
	if err != nil || v != 42 || st.commits != 2 {
		t.Fatalf("WithTxValue = %d, %v (commits=%d)", v, err, st.commits)
	}
	st.commitErr = errors.New("commit failed")
	if v, err := WithTxValue(db, func(*sql.Tx) (int, error) { return 7, nil }); err == nil || v != 0 {
		t.Fatalf("expected commit error with zero value, got %d %v", v, err)
	}
}

func TestOptionalRowAndNullTime(t *testing.T) {
	if found, err := OptionalRow(sql.ErrNoRows); found || err != nil {
		t.Fatalf("ErrNoRows = %v %v", found, err)
	}
	if found, err := OptionalRow(nil); !found || err != nil {
		t.Fatalf("nil = %v %v", found, err)
	}
	if NullTimePtr(sql.NullTime{}) != nil || NullTime(sql.NullTime{}) != nil {
		t.Fatal("invalid NullTime must return nil")
	}
	now := time.Unix(1700000000, 0).UTC()
	nt := sql.NullTime{Time: now, Valid: true}
	if p := NullTimePtr(nt); p == nil || !p.Equal(now) {
		t.Fatalf("NullTimePtr = %v", p)
	}
	if got := NullTime(nt); got != now {
		t.Fatalf("NullTime = %v", got)
	}
}
