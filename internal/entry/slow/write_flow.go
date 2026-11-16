package slow

import (
	"context"
	"errors"
	"fmt"
	"stake_indexer/constant"
	"stake_indexer/internal/component/pg"
	rdb "stake_indexer/internal/component/redis"
	"sync"

	redis "github.com/go-redis/redis/v8"
)

var ErrRewardConsumptionIncomplete = errors.New("reward consumption requires manual recovery")

// RewardStateMu excludes rollback while either snapshot consumer reads and
// persists a block. Consumers share the read lock; rollback holds it exclusively.
var RewardStateMu sync.RWMutex

const rewardConsumptionMarkerPrefix = "si:reward:in_progress:"

// Called under RewardStateMu so a failed rollback cannot release a consumer
// onto partially reverted state while the indexer is about to exit.
func ensureNoRewardRollback() error {
	marker, err := rdb.RdbBalanceClient.Get(ctx, constant.REDIS_INDEXER_ROLLBACK_MARKER_KEY).Result()
	if err == redis.Nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: read rollback marker failed: %w", ErrRewardConsumptionIncomplete, err)
	}
	return fmt.Errorf("%w: unfinished rollback %s", ErrRewardConsumptionIncomplete, marker)
}

func EnsureNoIncompleteRewardConsumption(checkCtx context.Context) error {
	if rdb.RdbBalanceClient == nil {
		return fmt.Errorf("cannot check reward consumption markers: Redis is not initialized")
	}
	for _, mode := range []string{"allocated", "pending"} {
		marker, err := rdb.RdbBalanceClient.Get(checkCtx, rewardConsumptionMarkerPrefix+mode).Result()
		if err == redis.Nil {
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s reward consumption marker failed: %w", mode, err)
		}
		return fmt.Errorf("%w: unfinished %s reward height %s; reconcile PG and Redis before clearing the marker", ErrRewardConsumptionIncomplete, mode, marker)
	}
	return nil
}

// BeginRewardPersistence must succeed before the first PG or Redis data write.
// Its marker has no expiry, so an interrupted write also blocks startup.
func BeginRewardPersistence(height uint32, pending bool) (key string, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrRewardConsumptionIncomplete, err)
		}
	}()
	if rdb.RdbBalanceClient == nil {
		return "", fmt.Errorf("cannot persist reward consumption marker: Redis is not initialized")
	}
	mode := "allocated"
	if pending {
		mode = "pending"
	}
	key = rewardConsumptionMarkerPrefix + mode
	started, err := rdb.RdbBalanceClient.SetNX(ctx, key, height, 0).Result()
	if err != nil {
		return "", fmt.Errorf("persist %s reward start marker at height %d failed: %w", mode, height, err)
	}
	if !started {
		return "", fmt.Errorf("unfinished %s reward consumption marker already exists", mode)
	}
	return key, nil
}

// CompleteRewardPersistence is called only after all writes and cleanup succeed.
func CompleteRewardPersistence(key string) error {
	if err := rdb.RdbBalanceClient.Del(ctx, key).Err(); err != nil {
		return fmt.Errorf("%w: clear reward consumption marker %s failed: %w", ErrRewardConsumptionIncomplete, key, err)
	}
	return nil
}

func runRewardSnapshotWriteFlow(height uint32, deltas []pgdb.IndexerAddrDelta) error {
	incrCmds := make(map[string]*redis.IntCmd, len(deltas))
	if err := rewardSyncManager.FlushBalanceChangesWithFinalizer(func(pipe redis.Pipeliner) {
		for _, item := range deltas {
			if item.Delta == 0 {
				continue
			}
			key := constant.GetSnapshotBalanceKey(item.Address)
			incrCmds[key] = pipe.IncrBy(ctx, key, item.Delta)
		}

		pipe.HSet(ctx, constant.TASK_INFO_KEYNAME,
			constant.TASK_SNAPSHOT_CONSUMER_HEIGHT, height,
		)
		pipe.HSet(ctx, constant.GetStakeIndexerStatusKey(), "stake_reward_sync_height", height)
	}); err != nil {
		return err
	}
	if err := cleanupZeroSnapshotBalances(incrCmds); err != nil {
		return err
	}
	return nil
}
