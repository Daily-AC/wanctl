package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/fstest"
)

type memState struct {
	applied []int64
	execs   []string
	failOn  string
}

type memConnector struct{ st *memState }

func (c memConnector) Connect(context.Context) (driver.Conn, error) { return &memConn{st: c.st}, nil }
func (c memConnector) Driver() driver.Driver                        { return nil }

type memConn struct{ st *memState }

func (c *memConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *memConn) Close() error                        { return nil }
func (c *memConn) Begin() (driver.Tx, error)           { return &memTx{}, nil }
func (c *memConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &memRows{vals: append([]int64(nil), c.st.applied...)}, nil
}
func (c *memConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if c.st.failOn != "" && strings.Contains(q, c.st.failOn) {
		return nil, errors.New("boom")
	}
	if strings.HasPrefix(q, "INSERT INTO schema_migrations") {
		c.st.applied = append(c.st.applied, args[0].Value.(int64))
	} else if !strings.HasPrefix(q, "CREATE TABLE") {
		c.st.execs = append(c.st.execs, q)
	}
	return driver.RowsAffected(1), nil
}

type memTx struct{}

func (*memTx) Commit() error   { return nil }
func (*memTx) Rollback() error { return nil }

type memRows struct {
	vals []int64
	idx  int
}

func (*memRows) Columns() []string { return []string{"version"} }
func (*memRows) Close() error      { return nil }
func (r *memRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.vals) {
		return io.EOF
	}
	dest[0] = r.vals[r.idx]
	r.idx++
	return nil
}

func TestRunAppliesOnceAndRejectsBadNames(t *testing.T) {
	st := &memState{}
	db := sql.OpenDB(memConnector{st: st})
	defer db.Close()

	files := fstest.MapFS{
		"migrations/001_init.sql":  {Data: []byte("SQL1")},
		"migrations/002_extra.sql": {Data: []byte("SQL2")},
	}
	if err := Run(db, files); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if len(st.execs) != 2 || st.execs[0] != "SQL1" || st.execs[1] != "SQL2" {
		t.Fatalf("execs = %v", st.execs)
	}
	if err := Run(db, files); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(st.execs) != 2 {
		t.Fatalf("re-applied migrations: %v", st.execs)
	}
	bad := fstest.MapFS{"migrations/nope.sql": {Data: []byte("X")}}
	if err := Run(db, bad); err == nil {
		t.Fatal("expected error for invalid filename")
	}
}
