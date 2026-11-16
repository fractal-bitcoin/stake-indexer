package bootstrap

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pgdb "stake_indexer/internal/component/pg"
)

type claimedRewardConnector struct {
	driver.Connector
	begin func() (driver.Tx, error)
	exec  func(string, []driver.NamedValue) (driver.Result, error)
	query func(string, []driver.NamedValue) (driver.Rows, error)
}

func (c claimedRewardConnector) Driver() driver.Driver { return nil }
func (c claimedRewardConnector) Connect(context.Context) (driver.Conn, error) {
	return &claimedRewardConn{connector: c}, nil
}

type claimedRewardConn struct {
	driver.Conn
	connector claimedRewardConnector
}

func (c *claimedRewardConn) Close() error              { return nil }
func (c *claimedRewardConn) Begin() (driver.Tx, error) { return c.connector.begin() }
func (c *claimedRewardConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.connector.exec(q, args)
}
func (c *claimedRewardConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	return c.connector.query(q, args)
}

func (*claimedRewardRows) Close() error { return nil }
func (r *claimedRewardRows) Next(values []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(values, r.values)
	r.values = nil
	return nil
}

type claimedRewardBackfillTx struct {
	committed, rolledBack bool
}

func (tx *claimedRewardBackfillTx) Commit() error   { tx.committed = true; return nil }
func (tx *claimedRewardBackfillTx) Rollback() error { tx.rolledBack = true; return nil }

type claimedRewardRows struct{ values []driver.Value }

func (*claimedRewardRows) Columns() []string {
	return []string{"txid", "user_address", "indexer_id", "reward_type", "amount", "height", "tx_idx"}
}

func TestBackfillStakeClaimedRewards(t *testing.T) {
	oldDB := pgdb.StakeDB
	t.Cleanup(func() { pgdb.StakeDB = oldDB })
	first := pgdb.StakeClaimedReward{TxID: "missing", UserAddress: "user", RewardType: pgdb.StakeRewardTypeStake, Amount: 100, Height: 1784532, TxIdx: 575}
	second := first
	second.TxID = "existing"
	for _, tc := range []struct {
		name        string
		change      func(*pgdb.StakeClaimedReward)
		fail        bool
		allExisting bool
		allMissing  bool
	}{
		{name: "insert missing and preserve identical"},
		{name: "empty database", allMissing: true},
		{name: "repeated startup", allExisting: true},
		{name: "address conflict", change: func(r *pgdb.StakeClaimedReward) { r.UserAddress = "other" }},
		{name: "indexer conflict", change: func(r *pgdb.StakeClaimedReward) { r.IndexerID = "1:1" }},
		{name: "reward type conflict", change: func(r *pgdb.StakeClaimedReward) { r.RewardType = pgdb.StakeRewardTypeIndexer }},
		{name: "amount conflict", change: func(r *pgdb.StakeClaimedReward) { r.Amount++ }},
		{name: "height conflict", change: func(r *pgdb.StakeClaimedReward) { r.Height++ }},
		{name: "transaction index conflict", change: func(r *pgdb.StakeClaimedReward) { r.TxIdx++ }},
		{name: "insert failure", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			existing := second
			if tc.change != nil {
				tc.change(&existing)
			}
			tx := &claimedRewardBackfillTx{}
			execs, queries := 0, 0
			pgdb.StakeDB = sql.OpenDB(claimedRewardConnector{
				begin: func() (driver.Tx, error) { return tx, nil },
				exec: func(query string, args []driver.NamedValue) (driver.Result, error) {
					execs++
					if !strings.Contains(query, "ON CONFLICT (txid) DO NOTHING") || strings.Contains(query, "UPDATE") {
						t.Fatalf("backfill must not overwrite existing records: %s", query)
					}
					if len(args) != 7 {
						t.Fatalf("insert arguments = %v", args)
					}
					want := first
					if execs == 2 {
						want = second
					}
					values := []driver.Value{want.TxID, want.UserAddress, want.IndexerID, want.RewardType, int64(want.Amount), int64(want.Height), int64(want.TxIdx)}
					for i, value := range values {
						if args[i].Value != value {
							t.Fatalf("insert argument %d = %v, want %v", i, args[i].Value, value)
						}
					}
					if (execs == 1 && !tc.allExisting) || tc.allMissing {
						return driver.RowsAffected(1), nil
					}
					if tc.fail {
						return nil, errors.New("database unavailable")
					}
					return driver.RowsAffected(0), nil
				},
				query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
					queries++
					if !strings.Contains(query, "WHERE txid = $1 FOR UPDATE") || len(args) != 1 {
						t.Fatalf("unexpected existing record check: %s, %v", query, args)
					}
					row := existing
					if args[0].Value == first.TxID && tc.allExisting {
						row = first
					} else if args[0].Value != second.TxID {
						t.Fatalf("unexpected existing txid %v", args[0].Value)
					}
					return &claimedRewardRows{values: []driver.Value{
						row.TxID, row.UserAddress, row.IndexerID, row.RewardType,
						int64(row.Amount), int64(row.Height), int64(row.TxIdx),
					}}, nil
				},
			})
			defer pgdb.StakeDB.Close()
			inserted, err := backfillLegacyStakeClaimedRewards(context.Background(), []pgdb.StakeClaimedReward{first, second})
			wantError := tc.change != nil || tc.fail
			if (err != nil) != wantError {
				t.Fatalf("error = %v, want error = %v", err, wantError)
			}
			if tx.committed != !wantError || tx.rolledBack != wantError {
				t.Fatalf("transaction committed=%v, rolled back=%v", tx.committed, tx.rolledBack)
			}
			if wantError {
				if inserted != 0 || !strings.Contains(err.Error(), second.TxID) {
					t.Fatalf("failed backfill = (%d, %v), want no inserts and offending txid", inserted, err)
				}
			} else {
				wantInserted := 1
				if tc.allExisting {
					wantInserted = 0
				} else if tc.allMissing {
					wantInserted = 2
				}
				if inserted != wantInserted {
					t.Fatalf("inserted = %d, want %d", inserted, wantInserted)
				}
			}
			wantQueries := 1
			if tc.allExisting {
				wantQueries = 2
			} else if tc.allMissing || tc.fail {
				wantQueries = 0
			}
			if execs != 2 || queries != wantQueries {
				t.Fatalf("execs=%d, queries=%d", execs, queries)
			}
		})
	}
}

func TestLegacyStakeClaimedRewardsMatchHistoricalPayouts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "conf", "legacy_stake_claimed_rewards.yaml"))
	if err != nil {
		t.Fatalf("read historical payouts file: %v", err)
	}
	legacyStakeClaimedRewards, err := parseLegacyStakeClaimedRewards(raw)
	if err != nil {
		t.Fatalf("parse historical payouts: %v", err)
	}
	if len(legacyStakeClaimedRewards) != 20 {
		t.Fatalf("historical claim count = %d, want 20", len(legacyStakeClaimedRewards))
	}
	seen := make(map[string]bool)
	checksum := fnv.New64a()
	var total uint64
	for _, item := range legacyStakeClaimedRewards {
		if seen[item.TxID] || len(item.TxID) != 64 {
			t.Fatalf("duplicate or invalid historical txid %q", item.TxID)
		}
		seen[item.TxID] = true
		if item.IndexerID != "" || item.RewardType != pgdb.StakeRewardTypeStake {
			t.Fatalf("historical payout %s must remain a stake claim", item.TxID)
		}
		total += item.Amount
		fmt.Fprintf(checksum, "%s,%s,%q,%s,%d,%d,%d\n", item.TxID, item.UserAddress,
			item.IndexerID, item.RewardType, item.Amount, item.Height, item.TxIdx)
	}
	if total != 6_342_479_432 {
		t.Fatalf("historical claim total = %d, want 6342479432", total)
	}
	// Fingerprint of the original 20 CSV rows, including addresses and tx positions.
	if checksum.Sum64() != 0x8ce4d980d960fd89 {
		t.Fatalf("historical payout CSV checksum = %016x, differs from confirmed records", checksum.Sum64())
	}
}

func TestParseLegacyStakeClaimedRewards(t *testing.T) {
	row := `  - txid: "1150631e24c8b186fe58b9208c2c9b962933eac003f02f0da44615a3778f71ee"
    user_address: " user "
    indexer_id: ""
    reward_type: stake
    amount: 100
    height: 1784541
    tx_idx: 0
`
	valid := "legacy_stake_claimed_rewards:\n" + row
	items, err := parseLegacyStakeClaimedRewards([]byte(valid))
	if err != nil || len(items) != 1 {
		t.Fatalf("parse valid historical payout: items=%v, err=%v", items, err)
	}
	if items[0].UserAddress != "user" || items[0].Amount != 100 || items[0].Height != 1784541 || items[0].TxIdx != 0 {
		t.Fatalf("parsed historical payout = %+v", items[0])
	}
	for _, tc := range []struct{ name, raw string }{
		{"empty list", "legacy_stake_claimed_rewards: []"},
		{"duplicate txid", valid + row},
		{"invalid txid", strings.Replace(valid, items[0].TxID, strings.Repeat("z", 64), 1)},
		{"short txid", strings.Replace(valid, items[0].TxID, "abcd", 1)},
		{"missing address", strings.Replace(valid, " user ", "", 1)},
		{"zero amount", strings.Replace(valid, "amount: 100", "amount: 0", 1)},
		{"negative amount", strings.Replace(valid, "amount: 100", "amount: -1", 1)},
		{"missing height", strings.Replace(valid, "    height: 1784541\n", "", 1)},
		{"height overflow", strings.Replace(valid, "height: 1784541", "height: 4294967296", 1)},
		{"negative tx index", strings.Replace(valid, "tx_idx: 0", "tx_idx: -1", 1)},
		{"wrong reward type", strings.Replace(valid, "reward_type: stake", "reward_type: indexer", 1)},
		{"nonempty indexer", strings.Replace(valid, `indexer_id: ""`, `indexer_id: "1:1"`, 1)},
		{"unknown field", valid + "    typo: 1\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseLegacyStakeClaimedRewards([]byte(tc.raw)); err == nil {
				t.Fatal("expected invalid historical payout to be rejected")
			}
		})
	}
}

func TestSyncLegacyStakeClaimedRewardsRequiresReadableFile(t *testing.T) {
	for _, filename := range []string{" ", filepath.Join(t.TempDir(), "missing.yaml")} {
		if _, err := SyncLegacyStakeClaimedRewards(context.Background(), filename); err == nil {
			t.Fatalf("expected error for file %q", filename)
		}
	}
}

func TestParseEarlySupporterRewardCampaignFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "conf", "early_supporter_rewards.yaml"))
	if err != nil {
		t.Fatalf("read campaign file: %v", err)
	}
	items, err := parseEarlySupporterRewardAllocations(raw)
	if err != nil {
		t.Fatalf("parse campaign file: %v", err)
	}
	if len(items) != 562 {
		t.Fatalf("allocation count = %d, want 562", len(items))
	}

	var total uint64
	for _, item := range items {
		total += item.AllocateAmount
	}
	if total != 17_362_000_000_000 {
		t.Fatalf("allocation total = %d, want 17362000000000", total)
	}
}

func TestParseEarlySupporterRewardAllocations(t *testing.T) {
	raw := []byte(`early_supporter_rewards:
  - reward_address: bc1pstake
    amount: 100
  - reward_address: bc1pindexer
    amount: 200
    indexer_id: "1761438:1"
`)

	items, err := parseEarlySupporterRewardAllocations(raw)
	if err != nil {
		t.Fatalf("parse early supporter rewards: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("allocation count = %d, want 2", len(items))
	}
	if items[0].RewardType != pgdb.StakeRewardTypeEarlySupporterRewardStake || items[0].Height != pgdb.EarlySupporterRewardAllocationHeight {
		t.Fatalf("unexpected stake allocation: %#v", items[0])
	}
	if items[1].RewardType != pgdb.StakeRewardTypeEarlySupporterRewardIndexer || items[1].IndexerID != "1761438:1" {
		t.Fatalf("unexpected indexer allocation: %#v", items[1])
	}
}

func TestParseEarlySupporterRewardAllocationsRejectsInvalidEntries(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{name: "empty list", raw: "early_supporter_rewards: []\n"},
		{name: "zero amount", raw: "early_supporter_rewards:\n  - reward_address: bc1p\n    amount: 0\n"},
		{name: "invalid indexer", raw: "early_supporter_rewards:\n  - reward_address: bc1p\n    amount: 1\n    indexer_id: invalid\n"},
		{name: "duplicate", raw: "early_supporter_rewards:\n  - reward_address: bc1p\n    amount: 1\n  - reward_address: bc1p\n    amount: 2\n"},
		{name: "indexer has multiple recipients", raw: "early_supporter_rewards:\n  - reward_address: bc1pone\n    amount: 1\n    indexer_id: 1761438:1\n  - reward_address: bc1ptwo\n    amount: 2\n    indexer_id: 1761438:1\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseEarlySupporterRewardAllocations([]byte(tt.raw))
			if err == nil {
				t.Fatal("expected parse error")
			}
			if !strings.Contains(err.Error(), "early supporter") {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
