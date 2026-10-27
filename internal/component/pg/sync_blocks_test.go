package pgdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
)

type preparedBlockConnector struct {
	driver.Connector
	prepared bool
	err      error
}

func (c preparedBlockConnector) Driver() driver.Driver { return nil }
func (c preparedBlockConnector) Connect(context.Context) (driver.Conn, error) {
	return &preparedBlockConn{connector: c}, nil
}

type preparedBlockConn struct {
	driver.Conn
	connector preparedBlockConnector
}

func (c *preparedBlockConn) Close() error { return nil }
func (c *preparedBlockConn) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(q, "state <> 'committed'") {
		return nil, errors.New("guard must query uncommitted blocks")
	}
	return &preparedBlockRows{prepared: c.connector.prepared}, c.connector.err
}

type preparedBlockRows struct{ prepared bool }

func (*preparedBlockRows) Columns() []string { return []string{"height"} }
func (*preparedBlockRows) Close() error      { return nil }
func (r *preparedBlockRows) Next(values []driver.Value) error {
	if !r.prepared {
		return io.EOF
	}
	r.prepared = false
	values[0] = int64(101)
	return nil
}

func TestPreparedBlocksPreventRestart(t *testing.T) {
	oldDB := StakeDB
	t.Cleanup(func() { StakeDB = oldDB })
	for _, tc := range []struct {
		name string
		preparedBlockConnector
		wantError bool
	}{
		{"committed only", preparedBlockConnector{}, false},
		{"unfinished batch", preparedBlockConnector{prepared: true}, true},
		{"query failure", preparedBlockConnector{err: errors.New("database unavailable")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			StakeDB = sql.OpenDB(tc.preparedBlockConnector)
			defer StakeDB.Close()
			if err := EnsureNoPreparedSyncBlocks(context.Background()); (err != nil) != tc.wantError {
				t.Fatalf("guard error = %v, want error = %v", err, tc.wantError)
			}
		})
	}
}
