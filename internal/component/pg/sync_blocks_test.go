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
	query           func(string, []driver.NamedValue) (driver.Rows, error)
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
func (c *preparedBlockConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if c.connector.query != nil {
		return c.connector.query(q, args)
	}
	if strings.Contains(q, "SELECT height, block_reward_amount, release_percent FROM stake_allocated_rewards ORDER BY height DESC, id DESC LIMIT 1") {
		return &allocatedRewardRows{values: c.connector.allocatedReward}, c.connector.err
	}
	if !strings.Contains(q, "state <> 'committed'") {
		return nil, errors.New("guard must query uncommitted blocks")
	}
	return &preparedBlockRows{prepared: c.connector.prepared}, c.connector.err
}

type allocatedRewardRows struct{ values []driver.Value }

type rewardPoolRows struct{ allocatedRewardRows }

func (*rewardPoolRows) Columns() []string {
	return []string{"allocated_amount", "claimed_amount", "pending_claimed_amount"}
}

func TestRewardPoolLiabilityQueryCoversAllRewardTypes(t *testing.T) {
	oldDB := StakeDB
	t.Cleanup(func() { StakeDB = oldDB })
	for _, tc := range []struct {
		name string
		want StakeRewardPoolLiability
	}{
		{"before confirmation", StakeRewardPoolLiability{AllocatedAmount: 100, PendingClaimedAmount: 40}},
		{"after confirmation", StakeRewardPoolLiability{AllocatedAmount: 100, ClaimedAmount: 40}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			queries := 0
			db := sql.OpenDB(preparedBlockConnector{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
				queries++
				// Check the SQL contract: all reward types, including early supporters, are included.
				if strings.Contains(strings.ToLower(query), "reward_type") {
					return nil, errors.New("pool totals must not filter out reward types")
				}
				if len(args) != 1 || args[0].Value != stakeMempoolClaimOp {
					return nil, errors.New("pool query must only filter valid mempool claim operations")
				}
				return &rewardPoolRows{allocatedRewardRows{values: []driver.Value{
					int64(tc.want.AllocatedAmount), int64(tc.want.ClaimedAmount), int64(tc.want.PendingClaimedAmount),
				}}}, nil
			}})
			defer db.Close()
			StakeDB = db
			liability, err := GetStakeRewardPoolLiability(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if queries != 1 {
				t.Fatalf("pool components must use one snapshot query, got %d queries", queries)
			}
			if liability != tc.want {
				t.Fatalf("liability = %+v, want %+v", liability, tc.want)
			}
		})
	}
}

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
