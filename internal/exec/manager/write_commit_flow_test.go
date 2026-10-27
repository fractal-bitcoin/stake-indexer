package indexer

import (
	"context"
	"errors"
	rdb "stake_indexer/internal/component/redis"
	"stake_indexer/model"
	"testing"

	redis "github.com/go-redis/redis/v8"
)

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
