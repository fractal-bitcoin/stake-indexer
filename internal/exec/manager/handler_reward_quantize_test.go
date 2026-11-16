package indexer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"stake_indexer/conf"
	"stake_indexer/constant"
	pgdb "stake_indexer/internal/component/pg"
	rdb "stake_indexer/internal/component/redis"
	"stake_indexer/utils"
	"strings"
	"testing"

	redis "github.com/go-redis/redis/v8"
)

type ratioHistoryConnector struct {
	driver.Connector
	query func(string, []driver.NamedValue) (driver.Rows, error)
}

func (c ratioHistoryConnector) Driver() driver.Driver { return nil }
func (c ratioHistoryConnector) Connect(context.Context) (driver.Conn, error) {
	return ratioHistoryConn{connector: c}, nil
}

type ratioHistoryConn struct {
	driver.Conn
	connector ratioHistoryConnector
}

func (c ratioHistoryConn) Close() error { return nil }
func (c ratioHistoryConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.connector.query(query, args)
}

type ratioHistoryRows struct{ values []driver.Value }

type snapshotBindingRows struct{ done bool }

func (*snapshotBindingRows) Columns() []string {
	return []string{"user_address", "indexer_id", "address_type", "stake_address", "height", "txid", "tx_idx"}
}
func (*snapshotBindingRows) Close() error { return nil }
func (r *snapshotBindingRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, []driver.Value{"user", "12:3", "8", "stake", int64(100), "binding-tx", int64(0)})
	return nil
}

type snapshotBalanceClient struct {
	redis.UniversalClient
	pipe *snapshotBalancePipe
}

func (c snapshotBalanceClient) Pipeline() redis.Pipeliner { return c.pipe }

type snapshotBalancePipe struct {
	redis.Pipeliner
	key, value string
	err        error
}

func (p *snapshotBalancePipe) Get(_ context.Context, key string) *redis.StringCmd {
	if key != p.key {
		return redis.NewStringResult("", fmt.Errorf("unexpected snapshot key: %s", key))
	}
	return redis.NewStringResult(p.value, p.err)
}
func (p *snapshotBalancePipe) Exec(context.Context) ([]redis.Cmder, error) { return nil, p.err }
func (*snapshotBalancePipe) Close() error                                  { return nil }

func TestLoadSnapshotBalancesRejectsInvalidStoredValues(t *testing.T) {
	oldDB, oldRedis := pgdb.StakeDB, rdb.RdbBalanceClient
	t.Cleanup(func() { pgdb.StakeDB, rdb.RdbBalanceClient = oldDB, oldRedis })
	db := sql.OpenDB(ratioHistoryConnector{query: func(string, []driver.NamedValue) (driver.Rows, error) {
		return &snapshotBindingRows{}, nil
	}})
	defer db.Close()
	pgdb.StakeDB = db
	for _, pending := range []bool{false, true} {
		for _, tc := range []struct {
			name, value string
			readErr     error
			want        uint64
			wantErr     bool
		}{
			{name: "missing", readErr: redis.Nil},
			{name: "zero", value: "0"},
			{name: "positive", value: "25", want: 25},
			{name: "empty", wantErr: true},
			{name: "negative", value: "-1", wantErr: true},
			{name: "non-number", value: "abc", wantErr: true},
			{name: "overflow", value: "18446744073709551616", wantErr: true},
		} {
			t.Run(fmt.Sprintf("pending=%v/%s", pending, tc.name), func(t *testing.T) {
				key := constant.GetSnapshotBalanceKey("stake")
				if pending {
					key = constant.GetPendingSnapshotBalanceKey("stake")
				}
				pipe := &snapshotBalancePipe{key: key, value: tc.value, err: tc.readErr}
				rdb.RdbBalanceClient = snapshotBalanceClient{pipe: pipe}
				m := newManagerWithMode(conf.DefaultConfig(), pending)
				err := m.LoadStakeBindingsToHeight(100, true)
				if (err != nil) != tc.wantErr {
					t.Fatalf("load error=%v, want error=%v", err, tc.wantErr)
				}
				if tc.wantErr {
					if m.stakeBindingsLoadedHeight != 0 || len(m.indexerToAddrStakeAmount) != 0 {
						t.Fatal("invalid snapshot must not publish a loaded height or stake amount")
					}
					// A retry at the same height must re-read the corrected snapshot.
					pipe.value, pipe.err = "25", nil
					if err := m.LoadStakeBindingsToHeight(100, true); err != nil {
						t.Fatal(err)
					}
					if got := m.indexerToAddrStakeAmount["12:3"]["user"]; got != 25 {
						t.Fatalf("reloaded balance=%d, want 25", got)
					}
					return
				}
				if got := m.indexerToAddrStakeAmount["12:3"]["user"]; got != tc.want || m.stakeBindingsLoadedHeight != 100 {
					t.Fatalf("balance=%d, loaded height=%d; want %d at height 100", got, m.stakeBindingsLoadedHeight, tc.want)
				}
			})
		}
	}
}

func (*ratioHistoryRows) Columns() []string { return []string{"index_ratio"} }
func (*ratioHistoryRows) Close() error      { return nil }
func (r *ratioHistoryRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		return io.EOF
	}
	dest[0] = r.values[0]
	r.values = nil
	return nil
}

type ratioSnapshotClient struct {
	redis.UniversalClient
	snapshotKey, delayedKey string
	snapshot                string
	delayed                 string
}

func (c ratioSnapshotClient) HGet(_ context.Context, key, field string) *redis.StringCmd {
	var value string
	switch key {
	case c.snapshotKey:
		value = c.snapshot
	case c.delayedKey:
		value = c.delayed
	default:
		return redis.NewStringResult("", fmt.Errorf("unexpected live-state read: %s/%s", key, field))
	}
	if value == "" {
		return redis.NewStringResult("", redis.Nil)
	}
	return redis.NewStringResult(value, nil)
}

func TestSnapshotRatioFallsBackToHistoricalCommission(t *testing.T) {
	oldDB, oldRedis, oldCfg := pgdb.StakeDB, rdb.RdbBalanceClient, conf.StakeRewardCfg
	t.Cleanup(func() {
		pgdb.StakeDB, rdb.RdbBalanceClient, conf.StakeRewardCfg = oldDB, oldRedis, oldCfg
	})
	conf.StakeRewardCfg = conf.DefaultConfig()
	conf.StakeRewardCfg.CommissionActivationBlocks = 100
	queryErr := errors.New("history unavailable")
	for _, pending := range []bool{false, true} {
		for _, tc := range []struct {
			name      string
			height    uint32
			cutoff    int64
			snapshot  string
			delayed   string
			history   []driver.Value
			queryErr  error
			want      float64
			wantQuery bool
			wantErr   bool
		}{
			{name: "before activation delay", height: 50, cutoff: -50, history: []driver.Value{0.05}, want: 0.05, wantQuery: true},
			{name: "before first activation", height: 1099, cutoff: 999, history: []driver.Value{0.05}, want: 0.05, wantQuery: true},
			{name: "first activation boundary", height: 1100, cutoff: 1000, history: []driver.Value{0.08}, want: 0.08, wantQuery: true},
			{name: "before second activation", height: 1199, cutoff: 1099, history: []driver.Value{0.08}, want: 0.08, wantQuery: true},
			{name: "second activation boundary", height: 1200, cutoff: 1100, history: []driver.Value{0.10}, want: 0.10, wantQuery: true},
			{name: "existing snapshot", height: 1099, snapshot: "0.05", want: 0.05},
			{name: "zero is a valid snapshot", height: 1099, snapshot: "0", want: 0},
			{name: "apply delayed snapshot first", height: 1100, delayed: "0.08|1000|1100", want: 0.08},
			{name: "invalid snapshot", height: 1099, cutoff: 999, snapshot: "invalid", history: []driver.Value{0.05}, want: 0.05, wantQuery: true},
			{name: "missing registration", height: 1099, cutoff: 999, wantQuery: true, wantErr: true},
			{name: "query failure", height: 1099, cutoff: 999, queryErr: queryErr, wantQuery: true, wantErr: true},
		} {
			t.Run(fmt.Sprintf("pending=%v/%s", pending, tc.name), func(t *testing.T) {
				queried := false
				pgdb.StakeDB = sql.OpenDB(ratioHistoryConnector{query: func(query string, args []driver.NamedValue) (driver.Rows, error) {
					queried = true
					for _, fragment := range []string{
						"COALESCE", "r.index_ratio", "e.indexer_id = r.indexer_id", "e.op = 'commission_rate'",
						"e.biz_invalid_flags = 0", "e.height <= $3", "e.height <> $4", "r.height <= $2",
						"ORDER BY e.height DESC, e.tx_idx DESC, e.txid DESC",
					} {
						if !strings.Contains(query, fragment) {
							t.Errorf("history query missing %q", fragment)
						}
					}
					wantArgs := []interface{}{"12:3", int64(tc.height), tc.cutoff, int64(constant.MEMPOOL_HEIGHT)}
					if len(args) != len(wantArgs) {
						t.Fatalf("history args = %v", args)
					}
					for i, want := range wantArgs {
						if args[i].Value != want {
							t.Errorf("argument %d = %v, want %v", i, args[i].Value, want)
						}
					}
					return &ratioHistoryRows{values: tc.history}, tc.queryErr
				}})
				defer pgdb.StakeDB.Close()
				m := newManagerWithMode(conf.StakeRewardCfg, pending)
				snapshotKey := constant.REDIS_STAKE_INDEXER_RATIO_SNAPSHOT_KEY
				delayedKey := constant.REDIS_STAKE_INDEXER_RATIO_SNAPSHOT_DELAYED_COMMISSION_KEY
				if pending {
					snapshotKey = constant.REDIS_STAKE_PENDING_INDEXER_RATIO_SNAPSHOT_KEY
					delayedKey = constant.REDIS_STAKE_PENDING_INDEXER_RATIO_SNAPSHOT_DELAYED_COMMISSION_KEY
				}
				rdb.RdbBalanceClient = ratioSnapshotClient{snapshotKey: snapshotKey, delayedKey: delayedKey, snapshot: tc.snapshot, delayed: tc.delayed}
				// A newer live commission must never price this historical height.
				m.stageHSet(m.getIndexerInfoKey("12:3"), map[string]interface{}{"index_ratio": "0.15"})
				got, err := m.getIndexerSnapshotRatio(tc.height, "12:3")
				if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
					t.Fatalf("ratio = %v, error = %v; want %v, error=%v", got, err, tc.want, tc.wantErr)
				}
				if tc.queryErr != nil && !errors.Is(err, tc.queryErr) {
					t.Fatalf("query failure not propagated: %v", err)
				}
				if queried != tc.wantQuery {
					t.Fatalf("queried history = %v, want %v", queried, tc.wantQuery)
				}
			})
		}
	}
}

func TestQuantizeReward(t *testing.T) {
	if got := utils.QuantizeReward(1.5, false); got != 2 {
		t.Fatalf("rounding mode expected 2, got %d", got)
	}
	if got := utils.QuantizeReward(1.5, true); got != 1 {
		t.Fatalf("truncation mode expected 1, got %d", got)
	}
	if got := utils.QuantizeReward(0.9999999999, true); got != 1 {
		t.Fatalf("truncation with epsilon expected 1, got %d", got)
	}
}

func TestShouldUseRewardTruncation(t *testing.T) {
	checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	if shouldUseRewardTruncation(checkpoint - 1) {
		t.Fatalf("height before checkpoint should use rounding")
	}
	if !shouldUseRewardTruncation(checkpoint) {
		t.Fatalf("checkpoint height should use truncation")
	}
}

func TestResolveRewardProofWindow(t *testing.T) {
	origin := conf.StakeRewardCfg
	cfg := conf.DefaultConfig()
	cfg.ProofWindow = 20160
	cfg.DelaySubmitStage2StepBlocks = 50
	cfg.DelaySubmitStage2StepPercent = 20
	cfg.DelaySubmitStage3Blocks = []uint32{10, 20, 30, 40, 50, 60, 70}
	conf.StakeRewardCfg = cfg
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	stage2Checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	stage3Checkpoint := conf.StakeRewardCfg.Stage3StartHeight
	if got := resolveRewardProofWindow(stage2Checkpoint - 1); got != 20160 {
		t.Fatalf("phase-1 proof window expected 20160, got %d", got)
	}
	if got := resolveRewardProofWindow(stage2Checkpoint); got != 250 {
		t.Fatalf("phase-2 proof window expected 250, got %d", got)
	}
	if got := resolveRewardProofWindow(stage3Checkpoint); got != 70 {
		t.Fatalf("phase-3 proof window expected 70, got %d", got)
	}
}

func TestResolveDelaySubmitStakePercent(t *testing.T) {
	checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	proof := pgdb.StakeProof{
		ProveBlockHeight: 1000,
		Height:           1000,
		VerifyStatus:     pgdb.StakeProofVerifyValidDelayed,
	}

	if got := resolveDelaySubmitStakePercent(checkpoint-1, proof); got != 95 {
		t.Fatalf("phase-1 delayed stake percent expected 95, got %d", got)
	}

	cases := []struct {
		delay uint32
		want  uint64
	}{
		{99, 100},
		{100, 100},
		{101, 90},
		{199, 90},
		{200, 90},
		{201, 80},
		{900, 20},
		{901, 10},
		{1000, 10},
		{1001, 0},
		{1100, 0},
	}
	for _, tc := range cases {
		proof.Height = proof.ProveBlockHeight + tc.delay
		if got := resolveDelaySubmitStakePercent(checkpoint, proof); got != tc.want {
			t.Fatalf("stage-2 delay %d stake percent expected %d, got %d", tc.delay, tc.want, got)
		}
	}

	proof.VerifyStatus = pgdb.StakeProofVerifyValid
	proof.Height = proof.ProveBlockHeight + 1000
	if got := resolveDelaySubmitStakePercent(checkpoint, proof); got != 100 {
		t.Fatalf("non-delayed stake percent expected 100, got %d", got)
	}
}

func TestResolveDelaySubmitStakePercent_Stage3Tiers(t *testing.T) {
	origin := conf.StakeRewardCfg
	cfg := conf.DefaultConfig()
	cfg.Stage3StartHeight = cfg.Stage2StartHeight + 1000
	conf.StakeRewardCfg = cfg
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	proof := pgdb.StakeProof{
		ProveBlockHeight: 1000,
		VerifyStatus:     pgdb.StakeProofVerifyValidDelayed,
	}
	cases := []struct {
		delay uint32
		want  uint64
	}{
		{0, 100},
		{1, 100},
		{720, 100},
		{721, 95},
		{840, 95},
		{841, 87},
		{960, 87},
		{961, 75},
		{1080, 75},
		{1081, 59},
		{1200, 59},
		{1201, 35},
		{1320, 35},
		{1321, 10},
		{1439, 10},
		{1440, 10},
		{1441, 0},
	}
	for _, tc := range cases {
		proof.Height = proof.ProveBlockHeight + tc.delay
		if got := resolveDelaySubmitStakePercent(cfg.Stage3StartHeight, proof); got != tc.want {
			t.Fatalf("stage-3 delay %d stake percent expected %d, got %d", tc.delay, tc.want, got)
		}
	}
}

func TestResolveDelaySubmitStakePercent_Stage3BlocksConfigurable(t *testing.T) {
	origin := conf.StakeRewardCfg
	cfg := conf.DefaultConfig()
	cfg.Stage3StartHeight = cfg.Stage2StartHeight + 1000
	cfg.DelaySubmitStage3Blocks = []uint32{10, 20, 30, 40, 50, 60, 70}
	conf.StakeRewardCfg = cfg
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	proof := pgdb.StakeProof{
		ProveBlockHeight: 1000,
		VerifyStatus:     pgdb.StakeProofVerifyValidDelayed,
	}
	cases := []struct {
		delay uint32
		want  uint64
	}{
		{10, 100},
		{11, 95},
		{20, 95},
		{21, 87},
		{60, 35},
		{61, 10},
		{70, 10},
		{71, 0},
	}
	for _, tc := range cases {
		proof.Height = proof.ProveBlockHeight + tc.delay
		if got := resolveDelaySubmitStakePercent(cfg.Stage3StartHeight, proof); got != tc.want {
			t.Fatalf("stage-3 configurable delay %d stake percent expected %d, got %d", tc.delay, tc.want, got)
		}
	}
}

func TestResolveDelaySubmitStakePercent_Configurable(t *testing.T) {
	origin := conf.StakeRewardCfg
	conf.StakeRewardCfg.DelaySubmitStage2StepBlocks = 50
	conf.StakeRewardCfg.DelaySubmitStage2StepPercent = 20
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	proof := pgdb.StakeProof{
		ProveBlockHeight: 1000,
		Height:           1100,
		VerifyStatus:     pgdb.StakeProofVerifyValidDelayed,
	}
	if got := resolveDelaySubmitStakePercent(checkpoint, proof); got != 80 {
		t.Fatalf("expected configurable stage-2 percent 80, got %d", got)
	}
}

func TestResolveDelaySubmitStakePercent_EachBlockPenaltyAfterFirstBlock(t *testing.T) {
	origin := conf.StakeRewardCfg
	conf.StakeRewardCfg.DelaySubmitStage2StepBlocks = 1
	conf.StakeRewardCfg.DelaySubmitStage2StepPercent = 10
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	proof := pgdb.StakeProof{
		ProveBlockHeight: 1000,
		VerifyStatus:     pgdb.StakeProofVerifyValidDelayed,
	}

	cases := []struct {
		delay uint32
		want  uint64
	}{
		{1, 100},
		{2, 90},
		{3, 80},
		{10, 10},
		{11, 0},
	}
	for _, tc := range cases {
		proof.Height = proof.ProveBlockHeight + tc.delay
		if got := resolveDelaySubmitStakePercent(checkpoint, proof); got != tc.want {
			t.Fatalf("stage-2 delay %d stake percent expected %d, got %d", tc.delay, tc.want, got)
		}
	}
}

func TestResolveRewardStakePercentByIndexer_UsesRewardAllowlistWindow(t *testing.T) {
	origin := conf.StakeRewardCfg
	cfg := conf.DefaultConfig()
	cfg.IndexerAllowlistWindows = []conf.IndexerAllowlistWindow{
		{StartHeight: 100, EndHeight: 200, IndexerIDs: []string{"12:3"}},
	}
	conf.StakeRewardCfg = cfg
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	proofs := []pgdb.StakeProof{
		{IndexerID: "12:3", ProveBlockHeight: 100, Height: 100, VerifyStatus: pgdb.StakeProofVerifyValid},
		{IndexerID: "12:4", ProveBlockHeight: 100, Height: 100, VerifyStatus: pgdb.StakeProofVerifyValid},
	}

	inside := resolveRewardStakePercentByIndexer(100, proofs)
	if len(inside) != 1 || inside["12:3"] != 100 {
		t.Fatalf("inside allowlist window expected only listed indexer, got %#v", inside)
	}

	outside := resolveRewardStakePercentByIndexer(200, proofs)
	if len(outside) != 2 || outside["12:3"] != 100 || outside["12:4"] != 100 {
		t.Fatalf("outside allowlist window expected both indexers, got %#v", outside)
	}
}

func TestResolveRewardStakePercentByIndexer_UsesBestProof(t *testing.T) {
	origin := conf.StakeRewardCfg
	cfg := conf.DefaultConfig()
	conf.StakeRewardCfg = cfg
	t.Cleanup(func() {
		conf.StakeRewardCfg = origin
	})

	checkpoint := conf.StakeRewardCfg.Stage2StartHeight
	proofs := []pgdb.StakeProof{
		{IndexerID: "12:3", ProveBlockHeight: 1000, Height: 1200, VerifyStatus: pgdb.StakeProofVerifyValidDelayed},
		{IndexerID: "12:3", ProveBlockHeight: 1000, Height: 1000, VerifyStatus: pgdb.StakeProofVerifyValid},
		{IndexerID: "12:4", ProveBlockHeight: 1000, Height: 1400, VerifyStatus: pgdb.StakeProofVerifyValidDelayed},
		{IndexerID: "12:4", ProveBlockHeight: 1000, Height: 1200, VerifyStatus: pgdb.StakeProofVerifyValidDelayed},
	}

	got := resolveRewardStakePercentByIndexer(checkpoint, proofs)
	if got["12:3"] != 100 {
		t.Fatalf("indexer with valid proof should use 100 percent, got %#v", got)
	}
	if got["12:4"] != 90 {
		t.Fatalf("indexer with multiple delayed proofs should use best percent 90, got %#v", got)
	}
}
