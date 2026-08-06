package pgdb

import (
	"context"
	"fmt"
)

const stakeMempoolClaimOp = "FIP_101_PLEDEGED_REWARD"

type StakeRewardBalance struct {
	Stake   RewardAmountBalance
	Indexer RewardAmountBalance
}

type RewardAmountBalance struct {
	AllocatedAmount      uint64
	ClaimedAmount        uint64
	PendingClaimedAmount uint64
}

// GetStakeRewardBalanceByUserAddress loads all reward-balance components in one database snapshot.
func GetStakeRewardBalanceByUserAddress(ctx context.Context, userAddress string) (StakeRewardBalance, error) {
	if StakeDB == nil {
		return StakeRewardBalance{}, nil
	}

	const sqlText = `
SELECT
    COALESCE((
        SELECT SUM(allocate_amount)
        FROM stake_allocated_rewards
        WHERE user_address = $1 AND reward_type = $2
    ), 0),
    COALESCE((
        SELECT SUM(allocate_amount)
        FROM stake_allocated_rewards ar
        WHERE ar.reward_type = $3
          AND EXISTS (
              SELECT 1
              FROM stake_indexer_registers reg
              WHERE reg.indexer_id = ar.indexer_id AND reg.reward_address = $1
          )
    ), 0),
    COALESCE((
        SELECT SUM(amount)
        FROM stake_claimed_rewards
        WHERE user_address = $1 AND reward_type = $2
    ), 0),
    COALESCE((
        SELECT SUM(amount)
        FROM stake_claimed_rewards scr
        WHERE scr.reward_type = $3
          AND EXISTS (
              SELECT 1
              FROM stake_indexer_registers reg
              WHERE reg.indexer_id = scr.indexer_id AND reg.reward_address = $1
          )
    ), 0),
    COALESCE((
        SELECT SUM(amount)
        FROM stake_mempool_events
        WHERE op = $4
          AND user_address = $1
          AND indexer_id = ''
          AND biz_invalid_flags = 0
    ), 0),
    COALESCE((
        SELECT SUM(amount)
        FROM stake_mempool_events sme
        WHERE sme.op = $4
          AND sme.indexer_id <> ''
          AND sme.biz_invalid_flags = 0
          AND EXISTS (
              SELECT 1
              FROM stake_indexer_registers reg
              WHERE reg.indexer_id = sme.indexer_id AND reg.reward_address = $1
          )
    ), 0)
`

	var balance StakeRewardBalance
	if err := StakeDB.QueryRowContext(
		ctx,
		sqlText,
		userAddress,
		StakeRewardTypeStake,
		StakeRewardTypeIndexer,
		stakeMempoolClaimOp,
	).Scan(
		&balance.Stake.AllocatedAmount,
		&balance.Indexer.AllocatedAmount,
		&balance.Stake.ClaimedAmount,
		&balance.Indexer.ClaimedAmount,
		&balance.Stake.PendingClaimedAmount,
		&balance.Indexer.PendingClaimedAmount,
	); err != nil {
		return StakeRewardBalance{}, fmt.Errorf("get stake reward balance by user address failed: %w", err)
	}
	return balance, nil
}
