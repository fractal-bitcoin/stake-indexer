package bootstrap

import (
	"context"
	"fmt"
	"os"
	"strings"

	pgdb "stake_indexer/internal/component/pg"
	protocolparser "stake_indexer/internal/parser/protocol"

	"gopkg.in/yaml.v2"
)

type earlySupporterRewardFile struct {
	Rewards []earlySupporterReward `yaml:"early_supporter_rewards"`
}

type earlySupporterReward struct {
	RewardAddress string `yaml:"reward_address"`
	Amount        uint64 `yaml:"amount"`
	IndexerID     string `yaml:"indexer_id"`
}

// SyncEarlySupporterRewardAllocations replaces static campaign allocations from a YAML file.
func SyncEarlySupporterRewardAllocations(ctx context.Context, filename string) (int, error) {
	filename = strings.TrimSpace(filename)
	if filename == "" {
		return 0, fmt.Errorf("early supporter rewards file required")
	}

	raw, err := os.ReadFile(filename)
	if err != nil {
		return 0, fmt.Errorf("read early supporter rewards file: %w", err)
	}
	items, err := parseEarlySupporterRewardAllocations(raw)
	if err != nil {
		return 0, err
	}
	if err := pgdb.ReplaceEarlySupporterAllocatedRewards(ctx, items); err != nil {
		return 0, err
	}
	return len(items), nil
}

func parseEarlySupporterRewardAllocations(raw []byte) ([]pgdb.StakeAllocatedReward, error) {
	var cfg earlySupporterRewardFile
	if err := yaml.UnmarshalStrict(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse early supporter rewards yaml: %w", err)
	}
	if len(cfg.Rewards) == 0 {
		return nil, fmt.Errorf("early supporter rewards list is empty")
	}

	seen := make(map[string]struct{}, len(cfg.Rewards))
	indexerRecipients := make(map[string]string, len(cfg.Rewards))
	allocations := make([]pgdb.StakeAllocatedReward, 0, len(cfg.Rewards))
	for i, reward := range cfg.Rewards {
		reward.RewardAddress = strings.TrimSpace(reward.RewardAddress)
		reward.IndexerID = strings.TrimSpace(reward.IndexerID)
		if reward.RewardAddress == "" {
			return nil, fmt.Errorf("early supporter reward %d: reward_address required", i)
		}
		if reward.Amount == 0 {
			return nil, fmt.Errorf("early supporter reward %d: amount must be positive", i)
		}
		if reward.IndexerID != "" && !protocolparser.IsIndexerIDHeightTxIdx(reward.IndexerID) {
			return nil, fmt.Errorf("early supporter reward %d: invalid indexer_id", i)
		}

		key := reward.IndexerID + "\x00" + reward.RewardAddress
		if _, exists := seen[key]; exists {
			return nil, fmt.Errorf("early supporter reward %d: duplicate reward_address/indexer_id", i)
		}
		seen[key] = struct{}{}
		if existingAddress, exists := indexerRecipients[reward.IndexerID]; reward.IndexerID != "" && exists && existingAddress != reward.RewardAddress {
			return nil, fmt.Errorf("early supporter reward %d: indexer_id assigned to multiple reward addresses", i)
		}
		if reward.IndexerID != "" {
			indexerRecipients[reward.IndexerID] = reward.RewardAddress
		}

		rewardType := pgdb.StakeRewardTypeEarlySupporterRewardStake
		if reward.IndexerID != "" {
			rewardType = pgdb.StakeRewardTypeEarlySupporterRewardIndexer
		}
		allocations = append(allocations, pgdb.StakeAllocatedReward{
			UserAddress:    reward.RewardAddress,
			IndexerID:      reward.IndexerID,
			StakeAddress:   reward.RewardAddress,
			RewardType:     rewardType,
			Height:         pgdb.EarlySupporterRewardAllocationHeight,
			AllocateAmount: reward.Amount,
		})
	}
	return allocations, nil
}
