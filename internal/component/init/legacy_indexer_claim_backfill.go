package bootstrap

import (
	"context"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"stake_indexer/conf"
	logger "stake_indexer/internal/component/log"
	pgdb "stake_indexer/internal/component/pg"

	"go.uber.org/zap"
	"gopkg.in/yaml.v2"
)

const legacyIndexerClaimBackfillInterval = time.Minute

type LegacyIndexerClaimRewardFix struct {
	TxID      string
	IndexerID string
}

type legacyStakeClaimedRewardFile struct {
	Rewards []legacyStakeClaimedReward `yaml:"legacy_stake_claimed_rewards"`
}

type legacyStakeClaimedReward struct {
	TxID        string `yaml:"txid"`
	UserAddress string `yaml:"user_address"`
	IndexerID   string `yaml:"indexer_id"`
	RewardType  string `yaml:"reward_type"`
	Amount      uint64 `yaml:"amount"`
	Height      uint32 `yaml:"height"`
	TxIdx       uint32 `yaml:"tx_idx"`
}

// SyncLegacyStakeClaimedRewards restores confirmed historical payouts only on
// startup, independently of the sync height and FixLegacyIndexerClaimRewards.
func SyncLegacyStakeClaimedRewards(ctx context.Context, filename string) (int, error) {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return 0, fmt.Errorf("legacy stake claimed rewards file required")
	}
	raw, err := os.ReadFile(filename)
	if err != nil {
		return 0, fmt.Errorf("read legacy stake claimed rewards file: %w", err)
	}
	items, err := parseLegacyStakeClaimedRewards(raw)
	if err != nil {
		return 0, err
	}
	return backfillLegacyStakeClaimedRewards(ctx, items)
}

// backfillLegacyStakeClaimedRewards inserts missing historical claims without replacing
// existing data. Any conflicting record rolls back the entire startup backfill.
func backfillLegacyStakeClaimedRewards(ctx context.Context, items []pgdb.StakeClaimedReward) (int, error) {
	if pgdb.StakeDB == nil {
		return 0, fmt.Errorf("backfill claimed rewards: database not initialized")
	}
	tx, err := pgdb.StakeDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin claimed reward backfill: %w", err)
	}
	defer tx.Rollback()

	const insertSQL = `
INSERT INTO stake_claimed_rewards (
    txid, user_address, indexer_id, reward_type, amount, height, tx_idx
) VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (txid) DO NOTHING`
	const selectSQL = `
SELECT txid, user_address, indexer_id, reward_type, amount, height, tx_idx
FROM stake_claimed_rewards WHERE txid = $1 FOR UPDATE`
	inserted := 0
	for _, item := range items {
		result, err := tx.ExecContext(ctx, insertSQL, item.TxID, item.UserAddress,
			item.IndexerID, item.RewardType, item.Amount, item.Height, item.TxIdx)
		if err != nil {
			return 0, fmt.Errorf("backfill claimed reward %s: %w", item.TxID, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("read claimed reward backfill result %s: %w", item.TxID, err)
		}
		if n > 0 {
			inserted++
			continue
		}
		var existing pgdb.StakeClaimedReward
		if err := tx.QueryRowContext(ctx, selectSQL, item.TxID).Scan(
			&existing.TxID, &existing.UserAddress, &existing.IndexerID, &existing.RewardType,
			&existing.Amount, &existing.Height, &existing.TxIdx,
		); err != nil {
			return 0, fmt.Errorf("check existing claimed reward %s: %w", item.TxID, err)
		}
		if existing != item {
			return 0, fmt.Errorf("historical claimed reward %s conflicts with existing record: existing=%+v, expected=%+v", item.TxID, existing, item)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit claimed reward backfill: %w", err)
	}
	return inserted, nil
}

func parseLegacyStakeClaimedRewards(raw []byte) ([]pgdb.StakeClaimedReward, error) {
	var cfg legacyStakeClaimedRewardFile
	if err := yaml.UnmarshalStrict(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse legacy stake claimed rewards yaml: %w", err)
	}
	if len(cfg.Rewards) == 0 {
		return nil, fmt.Errorf("legacy stake claimed rewards list is empty")
	}
	items := make([]pgdb.StakeClaimedReward, 0, len(cfg.Rewards))
	seen := make(map[string]bool, len(cfg.Rewards))
	for i, reward := range cfg.Rewards {
		reward.TxID = strings.ToLower(strings.TrimSpace(reward.TxID))
		reward.UserAddress = strings.TrimSpace(reward.UserAddress)
		reward.IndexerID = strings.TrimSpace(reward.IndexerID)
		reward.RewardType = strings.TrimSpace(reward.RewardType)
		txid, err := hex.DecodeString(reward.TxID)
		if err != nil || len(txid) != 32 {
			return nil, fmt.Errorf("legacy stake claimed reward %d: invalid txid", i)
		}
		if seen[reward.TxID] {
			return nil, fmt.Errorf("legacy stake claimed reward %d: duplicate txid %s", i, reward.TxID)
		}
		seen[reward.TxID] = true
		if reward.UserAddress == "" || reward.Amount == 0 || reward.Height == 0 {
			return nil, fmt.Errorf("legacy stake claimed reward %d: user_address, positive amount and height required", i)
		}
		if reward.IndexerID != "" || reward.RewardType != pgdb.StakeRewardTypeStake {
			return nil, fmt.Errorf("legacy stake claimed reward %d: empty indexer_id and stake reward_type required", i)
		}
		items = append(items, pgdb.StakeClaimedReward{
			TxID: reward.TxID, UserAddress: reward.UserAddress, IndexerID: reward.IndexerID,
			RewardType: reward.RewardType, Amount: reward.Amount, Height: reward.Height, TxIdx: reward.TxIdx,
		})
	}
	return items, nil
}

func StartLegacyIndexerClaimRewardBackfill(ctx context.Context, fixes map[string]string) {
	if !conf.StakeRewardCfg.FixLegacyIndexerClaimRewards {
		return
	}
	if len(fixes) == 0 {
		return
	}

	pending := make(map[string]string, len(fixes))
	for txid, indexerID := range fixes {
		if txid == "" || indexerID == "" {
			continue
		}
		pending[txid] = indexerID
	}
	if len(pending) == 0 {
		return
	}

	go runLegacyIndexerClaimRewardBackfill(ctx, pending, legacyIndexerClaimBackfillInterval)
}

func runLegacyIndexerClaimRewardBackfill(ctx context.Context, pending map[string]string, interval time.Duration) {
	if interval <= 0 {
		interval = legacyIndexerClaimBackfillInterval
	}

	logger.Log.Info("legacy indexer claim reward backfill started", zap.Int("pending", len(pending)))
	defer logger.Log.Info("legacy indexer claim reward backfill stopped")

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastStatusLog := time.Time{}
	for {
		updated, fixed, errCount := backfillLegacyIndexerClaimRewardOnce(ctx, pending)
		addressFixResult, addressFixErr := pgdb.FixIndexerClaimRewardUserAddresses(ctx)
		if addressFixErr != nil {
			errCount++
			logger.Log.Warn("indexer claim reward user address backfill failed", zap.Error(addressFixErr))
		}
		if addressFixResult.Updated > 0 {
			logger.Log.Info("indexer claim reward user addresses fixed", zap.Int64("updated", addressFixResult.Updated))
		}
		if len(pending) == 0 {
			logger.Log.Info("legacy indexer claim reward backfill completed", zap.Int("fixed", fixed), zap.Int("updated", updated), zap.Int64("address_updated", addressFixResult.Updated))
			return
		}
		if updated > 0 || addressFixResult.Updated > 0 || time.Since(lastStatusLog) >= 5*time.Minute {
			logger.Log.Info("legacy indexer claim reward backfill progress",
				zap.Int("pending", len(pending)),
				zap.Int("fixed", fixed),
				zap.Int("updated", updated),
				zap.Int64("address_updated", addressFixResult.Updated),
				zap.Int("errors", errCount))
			lastStatusLog = time.Now()
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func backfillLegacyIndexerClaimRewardOnce(ctx context.Context, pending map[string]string) (updated int, fixed int, errCount int) {
	for txid, indexerID := range pending {
		result, err := pgdb.EnsureLegacyIndexerClaimedRewardFixed(ctx, txid, indexerID)
		if err != nil {
			errCount++
			logger.Log.Warn("legacy indexer claim reward backfill failed",
				zap.String("txid", txid),
				zap.String("indexer_id", indexerID),
				zap.Error(err))
			continue
		}
		if result.Updated {
			updated++
			logger.Log.Info("legacy indexer claim reward fixed",
				zap.String("txid", txid),
				zap.String("indexer_id", indexerID))
		}
		if result.Fixed {
			fixed++
			delete(pending, txid)
		}
	}
	return updated, fixed, errCount
}
