package indexer

import (
	"context"
	"stake_indexer/conf"
	"stake_indexer/constant"
	rdb "stake_indexer/internal/component/redis"
	"sync"
	"testing"

	redis "github.com/go-redis/redis/v8"
)

// The fake implements only integer hash increments. An accidental read or
// absolute write panics, so the test also guards the Redis command contract.
type pendingTotalClient struct {
	redis.UniversalClient
	mu    sync.Mutex
	total int64
}

func (c *pendingTotalClient) Pipeline() redis.Pipeliner {
	return &pendingTotalPipe{client: c}
}

type pendingTotalPipe struct {
	redis.Pipeliner
	client *pendingTotalClient
	cmds   []redis.Cmder
}

func (p *pendingTotalPipe) HIncrBy(ctx context.Context, key, field string, delta int64) *redis.IntCmd {
	cmd := redis.NewIntCmd(ctx, "hincrby", key, field, delta)
	p.cmds = append(p.cmds, cmd)
	return cmd
}

func (p *pendingTotalPipe) Exec(context.Context) ([]redis.Cmder, error) {
	p.client.mu.Lock()
	defer p.client.mu.Unlock()
	for _, cmd := range p.cmds {
		p.client.total += cmd.Args()[3].(int64)
		cmd.(*redis.IntCmd).SetVal(p.client.total)
	}
	return p.cmds, nil
}

func (p *pendingTotalPipe) Close() error { return nil }

func TestPendingTotalIndependentConsumersPreserveBothUpdates(t *testing.T) {
	for _, initial := range []int64{100, 1<<53 + 1} {
		client := &pendingTotalClient{total: initial}
		oldClient := rdb.RdbBalanceClient
		rdb.RdbBalanceClient = client
		func() {
			defer func() { rdb.RdbBalanceClient = oldClient }()
			pending := NewPendingManager(conf.DefaultConfig())
			allocated := NewManager(conf.DefaultConfig())
			key := constant.GetStakeIndexerStatusKey()
			// Both consumers prepare their changes before either flushes.
			// Replacing 10 with 30 contributes +20, allocation contributes -30.
			pending.stageHIncrBy(key, stakeStatusPendingRewardTotalAmount, 30)
			pending.stageHIncrBy(key, stakeStatusPendingRewardTotalAmount, -10)
			allocated.stageHIncrBy(key, stakeStatusPendingRewardTotalAmount, -30)
			errs := make(chan error, 2)
			for _, m := range []*Manager{pending, allocated} {
				go func(m *Manager) { errs <- m.FlushBalanceChangesWithFinalizer(nil) }(m)
			}
			for i := 0; i < 2; i++ {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			if client.total != initial-10 {
				t.Fatalf("total = %d, want %d", client.total, initial-10)
			}
			// A successful flush consumes staged updates.
			for _, m := range []*Manager{pending, allocated} {
				if !m.slowState.isEmpty() {
					t.Fatal("successful flush retained staged changes")
				}
				if err := m.FlushBalanceChangesWithFinalizer(nil); err != nil {
					t.Fatal(err)
				}
			}
			if client.total != initial-10 {
				t.Fatal("empty flush changed total")
			}
		}()
	}
}
