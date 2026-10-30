package indexer

import (
	"context"
	"errors"
	"stake_indexer/conf"
	pgdb "stake_indexer/internal/component/pg"
	rdb "stake_indexer/internal/component/redis"
	rollbackpkg "stake_indexer/internal/entry/rollback"
	"stake_indexer/model"
	"testing"

	redis "github.com/go-redis/redis/v8"
)

func TestFinishParsedBatchRequiresWholeRange(t *testing.T) {
	oldStop := model.NeedStop
	oldNew, oldSpent := model.GlobalNewUtxoDataMap, model.GlobalSpentUtxoDataMap
	oldDelete, oldBalances := model.GlobalDeleteUtxoKeysMap, model.GlobalAddressBalanceDeltaMap
	t.Cleanup(func() {
		model.NeedStop = oldStop
		model.GlobalNewUtxoDataMap, model.GlobalSpentUtxoDataMap = oldNew, oldSpent
		model.GlobalDeleteUtxoKeysMap, model.GlobalAddressBalanceDeltaMap = oldDelete, oldBalances
		rollbackpkg.ResetIndexerArtifactStage()
	})
	for _, tc := range []struct {
		name      string
		stop      bool
		last      uint32
		txs       int
		staged    []uint32
		wantError bool
	}{
		{"complete", false, 101, 2, []uint32{100, 101}, false},
		{"stopped during second block", true, 100, 1, []uint32{100}, true},
		{"fetch ended early", false, 100, 1, []uint32{100}, true},
		{"stopped after final block", true, 101, 2, []uint32{100, 101}, true},
		{"missing block artifacts", false, 101, 2, []uint32{101}, true},
		{"no completed blocks", false, 0, 0, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rollbackpkg.ResetIndexerArtifactStage()
			for _, height := range tc.staged {
				if err := rollbackpkg.PersistIndexerBlockArtifacts(&model.Block{Height: height, Txs: []*model.Tx{{}}}); err != nil {
					t.Fatal(err)
				}
			}
			model.NeedStop = tc.stop
			model.GlobalNewUtxoDataMap = map[string]*model.TxoData{"partial-new": {}}
			model.GlobalSpentUtxoDataMap = map[string]*model.TxoData{"partial-spent": {}}
			model.GlobalDeleteUtxoKeysMap = map[string]struct{}{"partial-delete": {}}
			model.GlobalAddressBalanceDeltaMap = map[string]int64{"address": -100}
			m := NewManager(conf.DefaultConfig())
			m.MainChainHeight = 101
			m.BlocksOfChainByHeight[101] = &model.BlockIndexInfo{Height: 101}
			m.WaitForUpsert.StakeClaimedRewardList = []pgdb.StakeClaimedReward{{}}
			m.slowState.incrBy["partial"] = 100
			m.cacheStakeBinding("user", "12:3", "8", "stake")
			m.stakeBindingsLoadedHeight = 101
			if err := m.finishParsedBatch(100, 102, tc.last, tc.txs); (err != nil) != tc.wantError {
				t.Fatalf("finish error = %v, want error=%v", err, tc.wantError)
			}
			if !tc.wantError {
				if len(model.GlobalAddressBalanceDeltaMap) != 1 || len(m.WaitForUpsert.StakeClaimedRewardList) != 1 {
					t.Fatal("complete batch changes were discarded")
				}
				return
			}
			if len(model.GlobalNewUtxoDataMap)+len(model.GlobalSpentUtxoDataMap)+len(model.GlobalDeleteUtxoKeysMap)+len(model.GlobalAddressBalanceDeltaMap) != 0 {
				t.Fatal("incomplete batch retained UTXO or balance changes")
			}
			if len(m.WaitForUpsert.StakeClaimedRewardList) != 0 || !m.slowState.isEmpty() || len(m.stakeAddrToIndexer) != 0 || m.stakeBindingsLoadedHeight != 0 {
				t.Fatal("incomplete batch retained business writes or binding caches")
			}
			if _, err := rollbackpkg.BuildStagedBlockMapForRange(100, 100); err == nil {
				t.Fatal("incomplete batch retained block artifacts")
			}
			if m.MainChainHeight != 101 || m.BlocksOfChainByHeight[101] == nil || m.ctx == nil {
				t.Fatal("discard lost chain metadata needed for retry")
			}
		})
	}
}

type failingBalanceClient struct {
	redis.UniversalClient
	pipe *failingBalancePipe
}

func (c failingBalanceClient) Pipeline() redis.Pipeliner { return c.pipe }

type failingBalancePipe struct {
	redis.Pipeliner
	execErr    error
	executions int
}

func (p *failingBalancePipe) IncrBy(context.Context, string, int64) *redis.IntCmd {
	return redis.NewIntResult(100, nil)
}
func (p *failingBalancePipe) HSet(context.Context, string, ...interface{}) *redis.IntCmd {
	return redis.NewIntResult(1, nil)
}
func (p *failingBalancePipe) Exec(context.Context) ([]redis.Cmder, error) {
	p.executions++
	return nil, p.execErr
}
func (p *failingBalancePipe) Close() error { return nil }

func TestRealtimeBalanceWriteErrorsFailSubmission(t *testing.T) {
	oldClient, oldDeltas := rdb.RdbBalanceClient, model.GlobalAddressBalanceDeltaMap
	t.Cleanup(func() {
		rdb.RdbBalanceClient, model.GlobalAddressBalanceDeltaMap = oldClient, oldDeltas
	})
	model.GlobalAddressBalanceDeltaMap = map[string]int64{"address": 100}
	for _, tc := range []struct {
		name    string
		execErr error
	}{
		{"lost response", errors.New("connection lost after write")},
		{"nil response", redis.Nil},
		{"success", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pipe := &failingBalancePipe{execErr: tc.execErr}
			rdb.RdbBalanceClient = failingBalanceClient{pipe: pipe}
			wantSuccess := tc.execErr == nil
			if got := applyRealtimeBalances(nil, 101); got != wantSuccess {
				t.Fatalf("success = %v, want %v", got, wantSuccess)
			}
			if pipe.executions != 1 {
				t.Fatalf("pipeline executed %d times", pipe.executions)
			}
		})
	}
}
