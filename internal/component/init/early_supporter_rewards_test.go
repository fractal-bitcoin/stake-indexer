package bootstrap

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	pgdb "stake_indexer/internal/component/pg"
)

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
