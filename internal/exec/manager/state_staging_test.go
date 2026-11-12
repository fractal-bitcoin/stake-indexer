package indexer

import (
	"context"
	"errors"
	"fmt"
	"stake_indexer/conf"
	"stake_indexer/constant"
	rdb "stake_indexer/internal/component/redis"
	"stake_indexer/internal/entry/slow"
	"sync"
	"testing"
	"time"

	redis "github.com/go-redis/redis/v8"
)

type rewardPersistenceClient struct {
	redis.UniversalClient
	markers                      map[string]string
	startErr, readErr, deleteErr error
}

func (c *rewardPersistenceClient) Get(_ context.Context, key string) *redis.StringCmd {
	if c.readErr != nil {
		return redis.NewStringResult("", c.readErr)
	}
	if value, ok := c.markers[key]; ok {
		return redis.NewStringResult(value, nil)
	}
	return redis.NewStringResult("", redis.Nil)
}

func (c *rewardPersistenceClient) SetNX(_ context.Context, key string, value interface{}, expiry time.Duration) *redis.BoolCmd {
	if expiry != 0 {
		return redis.NewBoolResult(false, errors.New("recovery marker must not expire"))
	}
	if _, exists := c.markers[key]; exists {
		return redis.NewBoolResult(false, nil)
	}
	c.markers[key] = fmt.Sprint(value)
	return redis.NewBoolResult(true, c.startErr)
}

func (c *rewardPersistenceClient) Del(_ context.Context, keys ...string) *redis.IntCmd {
	if c.deleteErr != nil {
		return redis.NewIntResult(0, c.deleteErr)
	}
	for _, key := range keys {
		delete(c.markers, key)
	}
	return redis.NewIntResult(int64(len(keys)), nil)
}

func TestRewardPersistenceBlocksReplayAndRestartAfterFailure(t *testing.T) {
	oldClient := rdb.RdbBalanceClient
	t.Cleanup(func() { rdb.RdbBalanceClient = oldClient })
	for _, pending := range []bool{false, true} {
		for _, failure := range []string{"interrupted write", "start response lost", "completion", "existing marker"} {
			t.Run(fmt.Sprintf("pending=%v/%s", pending, failure), func(t *testing.T) {
				client := &rewardPersistenceClient{markers: make(map[string]string)}
				rdb.RdbBalanceClient = client
				mode := "allocated"
				if pending {
					mode = "pending"
				}
				key := "si:reward:in_progress:" + mode
				cause := errors.New(failure)
				switch failure {
				case "start response lost":
					client.startErr = cause
				case "completion":
					client.deleteErr = cause
				case "existing marker":
					client.markers[key] = "99"
				}
				markerKey, err := slow.BeginRewardPersistence(101, pending)
				if failure == "start response lost" || failure == "existing marker" {
					if !errors.Is(err, slow.ErrRewardConsumptionIncomplete) || markerKey != "" {
						t.Fatalf("marker failure must prevent starting writes: key=%q err=%v", markerKey, err)
					}
					if failure == "start response lost" && !errors.Is(err, cause) {
						t.Fatalf("lost original error: %v", err)
					}
				} else {
					if err != nil || markerKey != key || client.markers[key] != "101" {
						t.Fatalf("writes require a durable height marker: key=%q err=%v", markerKey, err)
					}
					// An interrupted PG/Redis write leaves the start marker intact.
					if failure == "completion" {
						err := slow.CompleteRewardPersistence(markerKey)
						if !errors.Is(err, slow.ErrRewardConsumptionIncomplete) || !errors.Is(err, cause) {
							t.Fatalf("completion failure must require recovery: %v", err)
						}
					}
				}
				if _, err := slow.BeginRewardPersistence(101, pending); !errors.Is(err, slow.ErrRewardConsumptionIncomplete) {
					t.Fatalf("replay not blocked: %v", err)
				}
				// Startup uses only persisted Redis state, independently of manager caches.
				if err := slow.EnsureNoIncompleteRewardConsumption(context.Background()); !errors.Is(err, slow.ErrRewardConsumptionIncomplete) {
					t.Fatalf("restart not blocked: %v", err)
				}
			})
		}
	}
}

func TestRewardPersistenceSuccessfulModesAndStartupChecks(t *testing.T) {
	oldClient := rdb.RdbBalanceClient
	t.Cleanup(func() { rdb.RdbBalanceClient = oldClient })
	client := &rewardPersistenceClient{markers: make(map[string]string)}
	rdb.RdbBalanceClient = client
	if err := slow.EnsureNoIncompleteRewardConsumption(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Independent consumers may both have an in-flight marker.
	allocatedKey, err := slow.BeginRewardPersistence(101, false)
	if err != nil {
		t.Fatal(err)
	}
	pendingKey, err := slow.BeginRewardPersistence(102, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(client.markers) != 2 {
		t.Fatal("independent consumers must retain separate markers")
	}
	if err := slow.CompleteRewardPersistence(allocatedKey); err != nil {
		t.Fatal(err)
	}
	if err := slow.CompleteRewardPersistence(pendingKey); err != nil {
		t.Fatal(err)
	}
	if len(client.markers) != 0 {
		t.Fatal("successful writes retained recovery markers")
	}
	if err := slow.EnsureNoIncompleteRewardConsumption(context.Background()); err != nil {
		t.Fatal(err)
	}
	client.readErr = errors.New("Redis unavailable")
	if err := slow.EnsureNoIncompleteRewardConsumption(context.Background()); !errors.Is(err, client.readErr) {
		t.Fatalf("startup ignored marker read failure: %v", err)
	}
	rdb.RdbBalanceClient = nil
	if err := slow.EnsureNoIncompleteRewardConsumption(context.Background()); err == nil {
		t.Fatal("startup accepted missing Redis")
	}
}

func TestFailedRewardCalculationDiscardsUncommittedStakeDeltas(t *testing.T) {
	for _, pending := range []bool{false, true} {
		m := newManagerWithMode(conf.DefaultConfig(), pending)
		// Simulate the committed snapshot loaded before processing height 101.
		m.cacheStakeBinding("user", "12:3", "8", "stake")
		m.stakeBindingsLoadedHeight = 101
		m.indexerToAddrStakeAmount["12:3"] = map[string]uint64{"user": 100}
		m.StageStakeBalanceDeltas(map[string]int64{"stake": 20})
		m.stageIncrBy("uncommitted reward", 10)
		m.DiscardRewardChanges()
		if m.stakeBindingsLoadedHeight != 0 || len(m.stakeAddrToIndexer) != 0 || len(m.indexerToAddrStakeAmount) != 0 || len(m.indexerToUserStakeAddress) != 0 || !m.slowState.isEmpty() {
			t.Fatal("failed attempt must force reload and discard all staged changes")
		}
		// The next attempt loads the unchanged committed snapshot and applies once.
		m.cacheStakeBinding("user", "12:3", "8", "stake")
		m.indexerToAddrStakeAmount["12:3"] = map[string]uint64{"user": 100}
		m.StageStakeBalanceDeltas(map[string]int64{"stake": 20})
		if got := m.indexerToAddrStakeAmount["12:3"]["user"]; got != 120 {
			t.Fatalf("retried stake = %d, want 120", got)
		}
	}
}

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
