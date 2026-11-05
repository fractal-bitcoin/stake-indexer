package rollback

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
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
	bindingsError bool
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
func (c *rollbackFailureConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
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
	balance    int64
	executions int
	marker     string
	startError bool
	readErr    error
	deleteErr  error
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

func (*rollbackFailureRedis) HGet(context.Context, string, string) *redis.StringCmd {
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
