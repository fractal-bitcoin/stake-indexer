package api

import (
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"stake_indexer/lib/midware"
)

func TestConcurrentMetricsRegistrationAndScraping(t *testing.T) {
	metricType := t.Name() + strconv.FormatInt(time.Now().UnixNano(), 10)
	const workers, requests = 32, 100
	start, stop, scraped := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(scraped)
		<-start
		for {
			midware.ServiceMetrics.Dump("-", "-", "-")
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < requests; j++ {
				midware.ServiceMetrics.Inc("counter", metricType)
				midware.ServiceMetrics.Observe("requests", metricType, time.Millisecond)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(stop)
	<-scraped
	dump := midware.ServiceMetrics.Dump("total", metricType, "past")
	for _, prefix := range []string{
		`counter_total{name="counter",type="` + metricType + `",stage="past"}`,
		`queries_total{name="requests",type="` + metricType + `",stage="past"}`,
	} {
		if strings.Count(dump, prefix) != 1 || !strings.Contains(dump, prefix+" "+strconv.Itoa(workers*requests)+"\n") {
			t.Fatalf("expected one metric with all %d updates for %s; dump=%s", workers*requests, prefix, dump)
		}
	}
}

func TestCalculateClaimableRewardAmount(t *testing.T) {
	tests := []struct {
		name                        string
		allocated, claimed, pending uint64
		want                        uint64
	}{
		{name: "unclaimed balance", allocated: 1000, claimed: 300, pending: 200, want: 500},
		{name: "fully claimed", allocated: 1000, claimed: 1000, pending: 0, want: 0},
		{name: "overclaimed balance is not negative", allocated: 1000, claimed: 1001, pending: 0, want: 0},
		{name: "pending claims can exhaust balance", allocated: 1000, claimed: 300, pending: 700, want: 0},
		{name: "overflowing claim total is not claimable", allocated: math.MaxUint64, claimed: math.MaxUint64, pending: 1, want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := calculateClaimableRewardAmount(tt.allocated, tt.claimed, tt.pending); got != tt.want {
				t.Fatalf("calculateClaimableRewardAmount(%d, %d, %d) = %d, want %d", tt.allocated, tt.claimed, tt.pending, got, tt.want)
			}
		})
	}
}

func TestUserRewardSummaryRespIncludesClaimTypeBreakdown(t *testing.T) {
	encoded, err := json.Marshal(UserRewardSummaryResp{
		AllocatedAmount:                      210,
		AllocatedStakeReward:                 70,
		AllocatedIndexerReward:               90,
		AllocatedEarlySupporterReward:        50,
		AllocatedEarlySupporterStakeReward:   20,
		AllocatedEarlySupporterIndexerReward: 30,
		ClaimedAmount:                        110,
		ClaimedStakeReward:                   40,
		ClaimedIndexerReward:                 60,
		ClaimedEarlySupporterReward:          10,
		ClaimedEarlySupporterStakeReward:     4,
		ClaimedEarlySupporterIndexerReward:   6,
		ClaimableAmount:                      100,
		ClaimableStakeReward:                 30,
		ClaimableIndexerReward:               30,
		ClaimableEarlySupporterReward:        40,
		ClaimableEarlySupporterStakeReward:   16,
		ClaimableEarlySupporterIndexerReward: 24,
	})
	if err != nil {
		t.Fatalf("marshal user reward summary response: %v", err)
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &data); err != nil {
		t.Fatalf("decode user reward summary response: %v", err)
	}
	for field, want := range map[string]uint64{
		"allocated_amount":                         210,
		"allocated_stake_reward":                   70,
		"allocated_indexer_reward":                 90,
		"allocated_early_supporter_reward":         50,
		"allocated_early_supporter_stake_reward":   20,
		"allocated_early_supporter_indexer_reward": 30,
		"claimed_amount":                           110,
		"claimed_stake_reward":                     40,
		"claimed_indexer_reward":                   60,
		"claimed_early_supporter_reward":           10,
		"claimed_early_supporter_stake_reward":     4,
		"claimed_early_supporter_indexer_reward":   6,
		"claimable_amount":                         100,
		"claimable_stake_reward":                   30,
		"claimable_indexer_reward":                 30,
		"claimable_early_supporter_reward":         40,
		"claimable_early_supporter_stake_reward":   16,
		"claimable_early_supporter_indexer_reward": 24,
	} {
		var got uint64
		if err := json.Unmarshal(data[field], &got); err != nil {
			t.Fatalf("decode %s: %v", field, err)
		}
		if got != want {
			t.Fatalf("%s = %d, want %d", field, got, want)
		}
	}
}
