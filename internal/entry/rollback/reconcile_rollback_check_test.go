package rollback

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"stake_indexer/conf"
	"stake_indexer/constant"
	pgdb "stake_indexer/internal/component/pg"
	rdb "stake_indexer/internal/component/redis"
	"strings"
	"testing"
	"time"

	"stake_indexer/model"

	redis "github.com/go-redis/redis/v8"
)

type rollbackFailureConnector struct {
	driver.Connector
	bindingsError      bool
	commissionStates   [][]driver.Value
	commissionQueryErr error
	commissionArgs     []driver.NamedValue
}

func (*rollbackFailureConnector) Driver() driver.Driver { return nil }
func (c *rollbackFailureConnector) Connect(context.Context) (driver.Conn, error) {
	return &rollbackFailureConn{fixture: c}, nil
}

type rollbackFailureConn struct {
	driver.Conn
	fixture *rollbackFailureConnector
}

func (*rollbackFailureConn) Close() error { return nil }
func (c *rollbackFailureConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(query, "COALESCE(active.index_ratio"):
		c.fixture.commissionArgs = args
		return &rollbackCommissionRows{rows: c.fixture.commissionStates}, c.fixture.commissionQueryErr
	case strings.Contains(query, "FROM stake_indexer_registers"):
		return &rollbackFailureRows{columns: []string{"indexer_id", "name", "reward_address", "user_address", "index_ratio", "last_update_height", "txid", "height", "tx_idx"}}, nil
	case strings.Contains(query, "FROM sync_blocks"):
		return &rollbackFailureRows{columns: []string{"height"}, values: []driver.Value{int64(101)}}, nil
	case strings.Contains(query, "FROM stake_bindings"):
		if c.fixture.bindingsError {
			return nil, errors.New("binding query failed")
		}
		return &rollbackFailureRows{columns: []string{"user_address", "indexer_id", "address_type", "stake_address", "height", "txid", "tx_idx"}}, nil
	case strings.Contains(query, "FROM indexer_addr_deltas"):
		return &rollbackFailureRows{columns: []string{"address", "delta"}, values: []driver.Value{"stake", int64(100)}}, nil
	default:
		return nil, fmt.Errorf("unexpected rollback query: %s", query)
	}
}

type rollbackFailureRows struct {
	columns []string
	values  []driver.Value
}

func (r *rollbackFailureRows) Columns() []string { return r.columns }
func (*rollbackFailureRows) Close() error        { return nil }
func (r *rollbackFailureRows) Next(dest []driver.Value) error {
	if r.values == nil {
		return io.EOF
	}
	copy(dest, r.values)
	r.values = nil
	return nil
}

type rollbackFailureRedis struct {
	redis.UniversalClient
	balance         int64
	executions      int
	marker          string
	startError      bool
	readErr         error
	deleteErr       error
	consumerHeights map[string]string
}

func (c *rollbackFailureRedis) Get(context.Context, string) *redis.StringCmd {
	if c.readErr != nil {
		return redis.NewStringResult("", c.readErr)
	}
	if c.marker == "" {
		return redis.NewStringResult("", redis.Nil)
	}
	return redis.NewStringResult(c.marker, nil)
}
func (c *rollbackFailureRedis) SetNX(_ context.Context, key string, value interface{}, expiry time.Duration) *redis.BoolCmd {
	if key != indexerRollbackMarkerKey || expiry != 0 {
		return redis.NewBoolResult(false, errors.New("rollback marker must persist without expiry"))
	}
	if c.marker != "" {
		return redis.NewBoolResult(false, nil)
	}
	c.marker = value.(string)
	if c.startError {
		return redis.NewBoolResult(false, errors.New("lost response after persisting start"))
	}
	return redis.NewBoolResult(true, nil)
}
func (c *rollbackFailureRedis) Del(context.Context, ...string) *redis.IntCmd {
	if c.deleteErr != nil {
		return redis.NewIntResult(0, c.deleteErr)
	}
	c.marker = ""
	return redis.NewIntResult(1, nil)
}

func (c *rollbackFailureRedis) HGet(_ context.Context, _ string, field string) *redis.StringCmd {
	if field == constant.TASK_SNAPSHOT_CONSUMER_HEIGHT || field == constant.TASK_PENDING_CONSUMER_HEIGHT {
		if height, ok := c.consumerHeights[field]; ok {
			return redis.NewStringResult(height, nil)
		}
		return redis.NewStringResult("", redis.Nil)
	}
	return redis.NewStringResult("101", nil)
}
func (c *rollbackFailureRedis) Pipeline() redis.Pipeliner {
	return &rollbackFailurePipe{client: c}
}

type rollbackFailurePipe struct {
	redis.Pipeliner
	client *rollbackFailureRedis
	delta  int64
}

func (p *rollbackFailurePipe) IncrBy(_ context.Context, _ string, delta int64) *redis.IntCmd {
	p.delta += delta
	return redis.NewIntResult(900, nil)
}
func (p *rollbackFailurePipe) Exec(context.Context) ([]redis.Cmder, error) {
	p.client.balance += p.delta
	p.client.executions++
	return nil, errors.New("response lost after applying balance reversal")
}
func (*rollbackFailurePipe) Close() error { return nil }

func TestFailedRollbackCannotBeRetriedOrRestarted(t *testing.T) {
	oldDB, oldBalance, oldUtxo := pgdb.StakeDB, rdb.RdbBalanceClient, rdb.RdbUtxoClient
	t.Cleanup(func() {
		pgdb.StakeDB, rdb.RdbBalanceClient, rdb.RdbUtxoClient = oldDB, oldBalance, oldUtxo
	})
	for _, tc := range []struct {
		name          string
		startError    bool
		bindingsError bool
	}{
		{"lost balance write response", false, false},
		{"lost start marker response", true, false},
		{"binding query failure", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &rollbackFailureConnector{bindingsError: tc.bindingsError}
			pgdb.StakeDB = sql.OpenDB(fixture)
			defer pgdb.StakeDB.Close()
			client := &rollbackFailureRedis{balance: 1000, startError: tc.startError}
			rdb.RdbBalanceClient, rdb.RdbUtxoClient = client, client
			if err := RollbackIndexerFromHeight(100); !errors.Is(err, ErrRollbackIncomplete) {
				t.Fatalf("failure must stop automatic retries: %v", err)
			}
			wantExecutions, wantBalance := 1, int64(900)
			if tc.startError || tc.bindingsError {
				wantExecutions, wantBalance = 0, 1000
			}
			if err := EnsureNoIncompleteRollback(ctx); err == nil {
				t.Fatal("startup must reject partial rollback")
			}
			if err := RollbackIndexerFromHeight(100); !errors.Is(err, ErrRollbackIncomplete) {
				t.Fatalf("retry must remain blocked: %v", err)
			}
			if client.executions != wantExecutions || client.balance != wantBalance {
				t.Fatalf("balance reversed again: executions=%d balance=%d", client.executions, client.balance)
			}
		})
	}
}

func TestRollbackRedisMarkerLifecycle(t *testing.T) {
	oldClient := rdb.RdbBalanceClient
	t.Cleanup(func() { rdb.RdbBalanceClient = oldClient })
	client := &rollbackFailureRedis{}
	rdb.RdbBalanceClient = client
	if err := EnsureNoIncompleteRollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := startIndexerRollback(100, 101); err != nil {
		t.Fatal(err)
	}
	if err := startIndexerRollback(99, 101); err == nil || client.marker != "100:101" {
		t.Fatal("unfinished rollback must not be overwritten")
	}
	client.deleteErr = errors.New("delete failed")
	if err := completeIndexerRollback(); !errors.Is(err, client.deleteErr) {
		t.Fatal("marker deletion failure must propagate")
	}
	if err := EnsureNoIncompleteRollback(ctx); err == nil {
		t.Fatal("failed completion must block startup")
	}
	client.deleteErr = nil
	if err := completeIndexerRollback(); err != nil {
		t.Fatal(err)
	}
	if err := EnsureNoIncompleteRollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := startIndexerRollback(102, 103); err != nil {
		t.Fatal(err)
	}
	client.readErr = errors.New("Redis unavailable")
	if err := EnsureNoIncompleteRollback(ctx); !errors.Is(err, client.readErr) {
		t.Fatal("marker read failure must block startup")
	}
}

type rollbackCommissionRows struct{ rows [][]driver.Value }

func (*rollbackCommissionRows) Columns() []string {
	return []string{"indexer_id", "index_ratio", "last_update_height", "delayed_ratio", "delayed_height"}
}
func (*rollbackCommissionRows) Close() error { return nil }
func (r *rollbackCommissionRows) Next(dest []driver.Value) error {
	if len(r.rows) == 0 {
		return io.EOF
	}
	copy(dest, r.rows[0])
	r.rows = r.rows[1:]
	return nil
}

type commissionRedis struct {
	redis.UniversalClient
	hashes     map[string]map[string]string
	execErr    error
	executions int
}

func (c *commissionRedis) Pipeline() redis.Pipeliner { return &commissionPipe{client: c} }

type commissionPipe struct {
	redis.Pipeliner
	client   *commissionRedis
	commands [][]interface{}
}

func (p *commissionPipe) Del(_ context.Context, keys ...string) *redis.IntCmd {
	args := []interface{}{"del"}
	for _, key := range keys {
		args = append(args, key)
	}
	p.commands = append(p.commands, args)
	return redis.NewIntResult(1, nil)
}
func (p *commissionPipe) HDel(_ context.Context, key string, fields ...string) *redis.IntCmd {
	args := []interface{}{"hdel", key}
	for _, field := range fields {
		args = append(args, field)
	}
	p.commands = append(p.commands, args)
	return redis.NewIntResult(1, nil)
}
func (p *commissionPipe) HSet(_ context.Context, key string, values ...interface{}) *redis.IntCmd {
	args := []interface{}{"hset", key}
	if len(values) == 1 {
		for field, value := range values[0].(map[string]interface{}) {
			args = append(args, field, value)
		}
	} else {
		args = append(args, values...)
	}
	p.commands = append(p.commands, args)
	return redis.NewIntResult(1, nil)
}
func (p *commissionPipe) Exec(context.Context) ([]redis.Cmder, error) {
	p.client.executions++
	for _, args := range p.commands {
		key := args[1].(string)
		switch args[0] {
		case "del":
			delete(p.client.hashes, key)
		case "hdel":
			for _, field := range args[2:] {
				delete(p.client.hashes[key], field.(string))
			}
		case "hset":
			if p.client.hashes[key] == nil {
				p.client.hashes[key] = make(map[string]string)
			}
			for i := 2; i < len(args); i += 2 {
				p.client.hashes[key][args[i].(string)] = fmt.Sprint(args[i+1])
			}
		}
	}
	return nil, p.client.execErr
}
func (*commissionPipe) Close() error { return nil }

func TestRollbackRebuildsCommissionState(t *testing.T) {
	oldDB, oldRedis, oldConfig := pgdb.StakeDB, rdb.RdbBalanceClient, conf.StakeRewardCfg
	t.Cleanup(func() { pgdb.StakeDB, rdb.RdbBalanceClient, conf.StakeRewardCfg = oldDB, oldRedis, oldConfig })
	conf.StakeRewardCfg.CommissionActivationBlocks = 100
	fixture := &rollbackFailureConnector{commissionStates: [][]driver.Value{
		{"registered", float64(.05), int64(100), nil, nil},
		{"active", float64(.07), int64(500), float64(.07), int64(500)},
		{"pending", float64(.07), int64(950), float64(.09), int64(950)},
	}}
	pgdb.StakeDB = sql.OpenDB(fixture)
	defer pgdb.StakeDB.Close()
	client := &commissionRedis{hashes: map[string]map[string]string{
		constant.REDIS_STAKE_INDEXER_DELAYED_COMMISSION_KEY:     {"removed": "0.15|1001|1101", "registered": "0.15|1001|1101"},
		constant.REDIS_STAKE_INDEXER_RATIO_SNAPSHOT_KEY:         {"pending": "0.03"},
		constant.REDIS_STAKE_PENDING_INDEXER_RATIO_SNAPSHOT_KEY: {"pending": "0.04"},
	}}
	rdb.RdbBalanceClient = client
	var previous []pgdb.StakeIndexerRegister
	for _, id := range []string{"registered", "active", "pending", "removed"} {
		previous = append(previous, pgdb.StakeIndexerRegister{IndexerID: id})
		client.hashes[constant.GetIndexerInfoKey(id)] = map[string]string{"index_ratio": "0.15", "last_update_height": "1001", "reward_total": "123"}
	}
	if err := rebuildIndexerCommissionState(1000, previous); err != nil {
		t.Fatal(err)
	}
	for id, expected := range map[string][3]string{
		"registered": {"0.05000000", "100", ""},
		"active":     {"0.07000000", "500", "0.07000000|500|600"},
		"pending":    {"0.07000000", "950", "0.09000000|950|1050"},
		"removed":    {"", "", ""},
	} {
		info := client.hashes[constant.GetIndexerInfoKey(id)]
		if info["index_ratio"] != expected[0] || info["last_update_height"] != expected[1] || client.hashes[constant.REDIS_STAKE_INDEXER_DELAYED_COMMISSION_KEY][id] != expected[2] {
			t.Fatalf("incorrect restored commission %s: info=%v delayed=%v", id, info, client.hashes[constant.REDIS_STAKE_INDEXER_DELAYED_COMMISSION_KEY])
		}
		if info["reward_total"] != "123" {
			t.Fatal("commission rebuild changed reward counters")
		}
	}
	if client.hashes[constant.REDIS_STAKE_INDEXER_RATIO_SNAPSHOT_KEY]["pending"] != "0.03" || client.hashes[constant.REDIS_STAKE_PENDING_INDEXER_RATIO_SNAPSHOT_KEY]["pending"] != "0.04" {
		t.Fatal("rollback overwrote independent consumer snapshots")
	}
	if len(fixture.commissionArgs) != 3 || fixture.commissionArgs[0].Value != int64(1000) || fixture.commissionArgs[1].Value != int64(900) {
		t.Fatalf("incorrect history cutoff: %v", fixture.commissionArgs)
	}
	fixture.commissionQueryErr = errors.New("history unavailable")
	if err := rebuildIndexerCommissionState(1000, previous); !errors.Is(err, fixture.commissionQueryErr) {
		t.Fatalf("ignored query failure: %v", err)
	}
	if client.executions != 1 {
		t.Fatal("failed history query mutated Redis")
	}
	fixture.commissionQueryErr = nil
	client.execErr = errors.New("lost Redis write response")
	if err := rebuildIndexerCommissionState(1000, previous); !errors.Is(err, client.execErr) {
		t.Fatalf("ignored partial write failure: %v", err)
	}
}

func TestRollbackStopsBeforeMutationsWhenConsumerOverlaps(t *testing.T) {
	oldDB, oldBalance, oldUtxo := pgdb.StakeDB, rdb.RdbBalanceClient, rdb.RdbUtxoClient
	t.Cleanup(func() { pgdb.StakeDB, rdb.RdbBalanceClient, rdb.RdbUtxoClient = oldDB, oldBalance, oldUtxo })
	pgdb.StakeDB = sql.OpenDB(&rollbackFailureConnector{})
	defer pgdb.StakeDB.Close()
	for _, field := range []string{constant.TASK_SNAPSHOT_CONSUMER_HEIGHT, constant.TASK_PENDING_CONSUMER_HEIGHT} {
		client := &rollbackFailureRedis{balance: 1000, consumerHeights: map[string]string{field: "100"}}
		rdb.RdbBalanceClient, rdb.RdbUtxoClient = client, client
		if err := RollbackIndexerFromHeight(100); !errors.Is(err, ErrRollbackIncomplete) || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("overlapping consumer not blocked: %v", err)
		}
		if client.executions != 0 || client.balance != 1000 || client.marker == "" {
			t.Fatal("overlap must preserve state and require manual recovery")
		}
		if err := EnsureNoIncompleteRollback(ctx); err == nil {
			t.Fatal("overlap must also block restart")
		}
	}
}

func TestPersistIndexerBlockArtifactsUndoRestoresOnlyPreexistingOutputs(t *testing.T) {
	previousStage := stagedIndexerBlocks
	stagedIndexerBlocks = nil
	t.Cleanup(func() { stagedIndexerBlocks = previousStage })

	const height = 100
	createdAndSpent := &model.TxoData{BlockHeight: height, Satoshi: 10}
	// This also covers a previous block in the same uncommitted batch: it must
	// still be restored when rolling back only the spending block.
	previousBlockOutput := &model.TxoData{BlockHeight: height - 1, Satoshi: 20}
	olderOutput := &model.TxoData{BlockHeight: height - 10, Satoshi: 30}
	unspentOutput := &model.TxoData{BlockHeight: height, Satoshi: 40}
	block := &model.Block{
		Height: height,
		Txs:    []*model.Tx{{}},
		ParseData: &model.ProcessBlock{
			NewUtxoDataMap: map[string]*model.TxoData{"unspent": unspentOutput},
			SpentUtxoDataMap: map[string]*model.TxoData{
				"same-block": createdAndSpent,
				"previous":   previousBlockOutput,
				"older":      olderOutput,
				"nil":        nil,
			},
		},
	}
	if err := PersistIndexerBlockArtifacts(block); err != nil {
		t.Fatal(err)
	}
	staged, err := BuildStagedBlockMapForRange(height, height)
	if err != nil {
		t.Fatal(err)
	}
	undo := staged[height]
	if len(undo.UndoSpent) != 2 {
		t.Fatalf("restored output count = %d, want 2", len(undo.UndoSpent))
	}
	for outpoint, want := range encodeUndoMap(map[string]*model.TxoData{
		"previous": previousBlockOutput, "older": olderOutput,
	}) {
		if !bytes.Equal(undo.UndoSpent[outpoint], want) {
			t.Fatalf("preexisting output %q not preserved", outpoint)
		}
	}
	if len(undo.UndoNew) != 1 || len(undo.UndoNew["unspent"]) == 0 {
		t.Fatal("new unspent output must still be deleted on rollback")
	}
	if block.ParseData.SpentUtxoDataMap["same-block"] != createdAndSpent {
		t.Fatal("same-block input data must remain available for business processing")
	}
}
