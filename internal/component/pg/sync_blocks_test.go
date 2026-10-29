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
	prepared        bool
	err             error
	allocatedReward []driver.Value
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
	if strings.Contains(q, "SELECT height, block_reward_amount, release_percent FROM stake_allocated_rewards ORDER BY height DESC, id DESC LIMIT 1") {
		return &allocatedRewardRows{values: c.connector.allocatedReward}, c.connector.err
	}
	if !strings.Contains(q, "state <> 'committed'") {
		return nil, errors.New("guard must query uncommitted blocks")
	}
	return &preparedBlockRows{prepared: c.connector.prepared}, c.connector.err
}

type allocatedRewardRows struct{ values []driver.Value }

func (*allocatedRewardRows) Columns() []string {
	return []string{"height", "block_reward_amount", "release_percent"}
}
func (*allocatedRewardRows) Close() error { return nil }
func (r *allocatedRewardRows) Next(values []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(values, r.values)
	r.values = nil
	return nil
}

func TestLatestStakeAllocatedRewardStatus(t *testing.T) {
	oldDB := StakeDB
	t.Cleanup(func() { StakeDB = oldDB })
	queryErr := errors.New("database unavailable")
	for _, tc := range []struct {
		name       string
		row        []driver.Value
		err        error
		wantHeight uint32
		wantAmount uint64
	}{
		{name: "persisted 30 percent", row: []driver.Value{int64(99), int64(1000), float64(30)}, wantHeight: 99, wantAmount: 300},
		{name: "round before stage 2", row: []driver.Value{int64(99), int64(5), float64(30)}, wantHeight: 99, wantAmount: 2},
		{name: "truncate at stage 2", row: []driver.Value{int64(100), int64(5), float64(30)}, wantHeight: 100, wantAmount: 1},
		{name: "fully released", row: []driver.Value{int64(101), int64(1000), float64(100)}, wantHeight: 101, wantAmount: 1000},
		{name: "no allocations"},
		{name: "query failure", err: queryErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			StakeDB = sql.OpenDB(preparedBlockConnector{allocatedReward: tc.row, err: tc.err})
			defer StakeDB.Close()
			height, amount, err := GetLatestStakeAllocatedRewardStatus(context.Background(), 100)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want %v", err, tc.err)
			}
			if height != tc.wantHeight || amount != tc.wantAmount {
				t.Fatalf("status = (%d, %d), want (%d, %d)", height, amount, tc.wantHeight, tc.wantAmount)
			}
		})
	}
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
