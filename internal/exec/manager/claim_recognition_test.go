package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	redis "github.com/go-redis/redis/v8"
	"stake_indexer/conf"
	pgdb "stake_indexer/internal/component/pg"
	rdb "stake_indexer/internal/component/redis"
	protocolparser "stake_indexer/internal/parser/protocol"
	"stake_indexer/model"
)

type claimPrevoutClient struct {
	redis.UniversalClient
	raw []byte
}

func (c claimPrevoutClient) Get(context.Context, string) *redis.StringCmd {
	return redis.NewStringResult(string(c.raw), nil)
}

func TestClaimSenderScriptsCheckAllMultisigKeys(t *testing.T) {
	oldClient := rdb.RdbUtxoClient
	t.Cleanup(func() { rdb.RdbUtxoClient = oldClient })
	_, victimPub := btcec.PrivKeyFromBytes([]byte{1})
	attackerKey, attackerPub := btcec.PrivKeyFromBytes([]byte{2})
	victim, err := btcutil.NewAddressPubKey(victimPub.SerializeCompressed(), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	attacker, err := btcutil.NewAddressPubKey(attackerPub.SerializeCompressed(), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	multisig, err := txscript.MultiSigScript([]*btcutil.AddressPubKey{victim, attacker}, 1)
	if err != nil {
		t.Fatal(err)
	}
	// The mixed script can actually be spent using only the second key.
	spend := wire.NewMsgTx(2)
	spend.AddTxIn(&wire.TxIn{Sequence: wire.MaxTxInSequenceNum})
	spend.AddTxOut(&wire.TxOut{Value: 900, PkScript: []byte{txscript.OP_TRUE}})
	signature, err := txscript.RawTxInSignature(spend, 0, multisig, txscript.SigHashAll, attackerKey)
	if err != nil {
		t.Fatal(err)
	}
	spend.TxIn[0].SignatureScript, err = txscript.NewScriptBuilder().AddOp(txscript.OP_0).AddData(signature).Script()
	if err != nil {
		t.Fatal(err)
	}
	engine, err := txscript.NewEngine(multisig, spend, 0, txscript.StandardVerifyFlags, nil, nil, 1000, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Execute(); err != nil {
		t.Fatalf("attacker-only spend fixture must be valid: %v", err)
	}

	p2pkh, err := txscript.PayToAddrScript(victim.AddressPubKeyHash())
	if err != nil {
		t.Fatal(err)
	}
	p2shAddress, err := btcutil.NewAddressScriptHash(multisig, &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	p2sh, err := txscript.PayToAddrScript(p2shAddress)
	if err != nil {
		t.Fatal(err)
	}
	witnessAddress, err := btcutil.NewAddressWitnessPubKeyHash(btcutil.Hash160(victimPub.SerializeCompressed()), &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	witnessScript, err := txscript.PayToAddrScript(witnessAddress)
	if err != nil {
		t.Fatal(err)
	}
	scriptHash := sha256.Sum256(multisig)
	p2wshAddress, err := btcutil.NewAddressWitnessScriptHash(scriptHash[:], &chaincfg.MainNetParams)
	if err != nil {
		t.Fatal(err)
	}
	p2wsh, err := txscript.PayToAddrScript(p2wshAddress)
	if err != nil {
		t.Fatal(err)
	}
	invalidKeyScript, err := txscript.NewScriptBuilder().AddOp(txscript.OP_1).AddData(victimPub.SerializeCompressed()).AddData(append([]byte{2}, bytes.Repeat([]byte{255}, 32)...)).AddOp(txscript.OP_2).AddOp(txscript.OP_CHECKMULTISIG).Script()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		script   []byte
		senders  []string
		accepted bool
	}{
		{"mixed multisig", multisig, []string{victim.EncodeAddress()}, false},
		{"all trusted multisig", multisig, []string{victim.EncodeAddress(), attacker.EncodeAddress()}, true},
		{"empty allowlist", multisig, nil, false},
		{"invalid multisig key", invalidKeyScript, []string{victim.EncodeAddress()}, false},
		{"P2PKH", p2pkh, []string{victim.EncodeAddress()}, true},
		{"P2SH", p2sh, []string{p2shAddress.EncodeAddress()}, true},
		{"P2WSH", p2wsh, []string{p2wshAddress.EncodeAddress()}, true},
		{"P2WPKH", witnessScript, []string{witnessAddress.EncodeAddress()}, true},
		{"empty script", nil, []string{victim.EncodeAddress()}, false},
		{"nonstandard", []byte{txscript.OP_TRUE}, []string{victim.EncodeAddress()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := conf.DefaultConfig()
			cfg.RewardClaimSenderAddressKeys = tc.senders
			m := NewManager(cfg)
			data := &model.TxoData{PkScript: tc.script, Satoshi: 1000}
			if got := m.shouldTrackTxoData(data); got != tc.accepted {
				t.Fatalf("tracked=%v, want %v", got, tc.accepted)
			}
			tx := &protocolparser.TxSnapshot{Inputs: []protocolparser.InputSnapshot{{OutpointKey: "prevout"}}, Outputs: []protocolparser.OutputSnapshot{{AddressKey: "receiver", Satoshi: 900}}}
			m.fillTxInputAddressesFromBlock(tx, &model.Block{ParseData: &model.ProcessBlock{SpentUtxoDataMap: map[string]*model.TxoData{"prevout": data}}})
			payload := &protocolparser.OpReturnPayload{Tag: protocolparser.TagPledgedReward}
			claim, err := m.buildStakeClaimedReward(100, tx, payload)
			if err != nil || (claim != nil) != tc.accepted {
				t.Fatalf("block claim=%v err=%v, accepted=%v", claim, err, tc.accepted)
			}
			buf, _ := data.Marshal(data.MakeMarshalBuf())
			rdb.RdbUtxoClient = claimPrevoutClient{raw: buf}
			mempoolTx := &protocolparser.TxSnapshot{Inputs: []protocolparser.InputSnapshot{{InputIdx: 0}}, Outputs: tx.Outputs}
			rawTx := &model.Tx{TxIns: []*model.TxIn{{InputOutpointKey: "prevout"}}}
			for attempt := 0; attempt < 2; attempt++ {
				m.fillTxInputAddressesFromMempoolTx(mempoolTx, rawTx)
				claim, err := m.buildStakeClaimedReward(100, mempoolTx, payload)
				if err != nil || (claim != nil) != tc.accepted {
					t.Fatalf("mempool claim=%v err=%v, accepted=%v", claim, err, tc.accepted)
				}
				if !tc.accepted && len(m.mempoolOutpointCache) != 0 {
					t.Fatal("rejected prevout entered address cache")
				}
			}
			// An unrelated input must not invalidate another legitimate sender input.
			if !tc.accepted {
				m.cfg.RewardClaimSenderAddressKeys = []string{victim.EncodeAddress()}
				tx.Inputs = append(tx.Inputs, protocolparser.InputSnapshot{AddressKey: victim.EncodeAddress()})
				if !m.hasRewardClaimSenderInput(tx) {
					t.Fatal("unrelated input rejected legitimate sender input")
				}
			}
		})
	}
}

const claimSenderAddress = "reward-claim-sender-address"

func newClaimTestManager() *Manager {
	cfg := conf.DefaultConfig()
	cfg.RewardClaimSenderAddressKeys = []string{claimSenderAddress}
	return NewManager(cfg)
}

func claimTestInputs() []protocolparser.InputSnapshot {
	return []protocolparser.InputSnapshot{{InputIdx: 0, AddressKey: claimSenderAddress, Satoshi: 1000}}
}

func TestBuildStakeClaimedReward_UsesFirstOutput(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-1",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "user-receiver-address", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagPledgedReward,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.UserAddress != "user-receiver-address" {
		t.Fatalf("unexpected recipient address: %s", item.UserAddress)
	}
	if item.Amount != 12345 {
		t.Fatalf("unexpected claim amount: %d", item.Amount)
	}
}

func TestBuildStakeClaimedReward_UsesStakeRewardTypeByDefault(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-stake-claim",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "shared-receiver-address", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagPledgedReward,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeStake {
		t.Fatalf("stake claim reward type expected %s, got %s", pgdb.StakeRewardTypeStake, item.RewardType)
	}
	if item.IndexerID != "" {
		t.Fatalf("stake claim indexer id expected empty, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_UsesIndexerRewardTypeWithIndexerID(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-indexer-claim",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "shared-receiver-address", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagPledgedReward,
		Fields: map[string]string{
			protocolparser.OpFieldIndexerID: "12:34",
		},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.UserAddress != "shared-receiver-address" {
		t.Fatalf("unexpected recipient address: %s", item.UserAddress)
	}
	if item.RewardType != pgdb.StakeRewardTypeIndexer {
		t.Fatalf("indexer claim reward type expected %s, got %s", pgdb.StakeRewardTypeIndexer, item.RewardType)
	}
	if item.IndexerID != "12:34" {
		t.Fatalf("indexer claim indexer id expected 12:34, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_UsesRegisteredIndexerUserAddress(t *testing.T) {
	m := newClaimTestManager()
	m.WaitForUpsert.StakeIndexerRegisterList = append(m.WaitForUpsert.StakeIndexerRegisterList, pgdb.StakeIndexerRegister{
		IndexerID:   "12:34",
		UserAddress: "indexer-owner-address",
	})
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-indexer-claim-owner",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "reward-receiver-address", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagPledgedReward,
		Fields: map[string]string{
			protocolparser.OpFieldIndexerID: "12:34",
		},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.UserAddress != "indexer-owner-address" {
		t.Fatalf("expected registered indexer user address, got %s", item.UserAddress)
	}
	if item.RewardType != pgdb.StakeRewardTypeIndexer {
		t.Fatalf("indexer claim reward type expected %s, got %s", pgdb.StakeRewardTypeIndexer, item.RewardType)
	}
	if item.IndexerID != "12:34" {
		t.Fatalf("indexer claim indexer id expected 12:34, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_FixesLegacyIndexerClaimByDefault(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "a56daf10ee0ba7f121292806ff39907a281f8c6c2da9f970c0530180ad88d451",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "legacy-indexer-receiver", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagPledgedReward,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeIndexer {
		t.Fatalf("legacy claim reward type expected %s, got %s", pgdb.StakeRewardTypeIndexer, item.RewardType)
	}
	if item.IndexerID != "1842346:1" {
		t.Fatalf("legacy claim indexer id expected 1842346:1, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_SkipsLegacyIndexerClaimFixWhenDisabled(t *testing.T) {
	cfg := conf.DefaultConfig()
	cfg.FixLegacyIndexerClaimRewards = false
	cfg.RewardClaimSenderAddressKeys = []string{claimSenderAddress}
	m := NewManager(cfg)
	tx := &protocolparser.TxSnapshot{
		TxID:   "a56daf10ee0ba7f121292806ff39907a281f8c6c2da9f970c0530180ad88d451",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "legacy-indexer-receiver", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagPledgedReward,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeStake {
		t.Fatalf("legacy claim reward type expected %s when disabled, got %s", pgdb.StakeRewardTypeStake, item.RewardType)
	}
	if item.IndexerID != "" {
		t.Fatalf("legacy claim indexer id expected empty when disabled, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_PayloadIndexerIDOverridesLegacyFix(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "a56daf10ee0ba7f121292806ff39907a281f8c6c2da9f970c0530180ad88d451",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "legacy-indexer-receiver", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagPledgedReward,
		Fields: map[string]string{
			protocolparser.OpFieldIndexerID: "999:1",
		},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeIndexer {
		t.Fatalf("claim reward type expected %s, got %s", pgdb.StakeRewardTypeIndexer, item.RewardType)
	}
	if item.IndexerID != "999:1" {
		t.Fatalf("payload indexer id expected 999:1, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_UsesEarlySupporterStakeRewardType(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-early-supporter-stake-claim",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "early-supporter-receiver", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagPledgedReward,
		Fields: map[string]string{
			protocolparser.OpFieldRewardClaimType: protocolparser.OpValueEarlySupporterReward,
		},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeEarlySupporterRewardStake {
		t.Fatalf("early supporter stake reward type expected %s, got %s", pgdb.StakeRewardTypeEarlySupporterRewardStake, item.RewardType)
	}
	if item.IndexerID != "" {
		t.Fatalf("early supporter stake claim indexer id expected empty, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_UsesEarlySupporterIndexerRewardType(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-early-supporter-indexer-claim",
		TxIdx:  7,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "early-supporter-receiver", Satoshi: 12345},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagPledgedReward,
		Fields: map[string]string{
			protocolparser.OpFieldRewardClaimType: protocolparser.OpValueEarlySupporterReward,
			protocolparser.OpFieldIndexerID:       "12:34",
		},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item == nil {
		t.Fatalf("buildStakeClaimedReward returned nil item")
	}
	if item.RewardType != pgdb.StakeRewardTypeEarlySupporterRewardIndexer {
		t.Fatalf("early supporter indexer reward type expected %s, got %s", pgdb.StakeRewardTypeEarlySupporterRewardIndexer, item.RewardType)
	}
	if item.IndexerID != "12:34" {
		t.Fatalf("early supporter indexer claim indexer id expected 12:34, got %s", item.IndexerID)
	}
}

func TestBuildStakeClaimedReward_RejectsNonClaimPayload(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:   "tx-2",
		TxIdx:  8,
		Inputs: claimTestInputs(),
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "user-receiver-address", Satoshi: 100},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagStake,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item != nil {
		t.Fatalf("expected nil item for non-claim payload")
	}
}

func TestShouldTrackStakeAddress_IncludesRewardClaimSenderAddress(t *testing.T) {
	m := newClaimTestManager()
	if !m.shouldTrackStakeAddress(claimSenderAddress) {
		t.Fatalf("expected reward claim sender address to be tracked")
	}
	if m.shouldTrackStakeAddress("untracked-address") {
		t.Fatalf("expected unrelated address to be untracked")
	}
}

func TestBuildStakeClaimedReward_RejectsUnconfiguredSenderInput(t *testing.T) {
	m := newClaimTestManager()
	tx := &protocolparser.TxSnapshot{
		TxID:  "tx-unconfigured-sender",
		TxIdx: 7,
		Inputs: []protocolparser.InputSnapshot{
			{InputIdx: 0, AddressKey: "other-input-address", Satoshi: 1000},
		},
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, AddressKey: "user-receiver-address", Satoshi: 100},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag:    protocolparser.TagPledgedReward,
		Fields: map[string]string{},
	}

	item, err := m.buildStakeClaimedReward(100, tx, payload)
	if err != nil {
		t.Fatalf("buildStakeClaimedReward returned error: %v", err)
	}
	if item != nil {
		t.Fatalf("expected nil item for claim with unconfigured sender input")
	}
}

func TestParseFIP101PayloadFromCSV_ClaimRejected(t *testing.T) {
	payload, _, err := protocolparser.ParseFIP101PayloadFromCSV([]byte("fip101,1,claim"), nil, "reward-claim-sender-address", "")
	if err == nil {
		t.Fatalf("expected error for inscription claim, got payload: %#v", payload)
	}
}

func TestParseFIP101PayloadFromCSV_ClaimWithIndexerIDRejected(t *testing.T) {
	payload, _, err := protocolparser.ParseFIP101PayloadFromCSV([]byte("fip101,1,claim,1:2"), nil, "reward-claim-sender-address", "")
	if err == nil {
		t.Fatalf("expected error for claim with indexer_id, got payload: %#v", payload)
	}
}

func TestTruncateRunes_NameTruncated(t *testing.T) {
	name := strings.Repeat("n", protocolparser.MaxIndexerNameLen+10)

	got := protocolparser.TruncateRunes(name, protocolparser.MaxIndexerNameLen)
	if len([]rune(got)) != protocolparser.MaxIndexerNameLen {
		t.Fatalf("expected truncated name length=%d, got=%d", protocolparser.MaxIndexerNameLen, len([]rune(got)))
	}
}

func TestParseFIP101PayloadFromCSV_RegisterQuotedCommaNameRejected(t *testing.T) {
	_, _, err := protocolparser.ParseFIP101PayloadFromCSV(
		[]byte(`fip101,1,register,100,bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kg3g4ty,"hello,world"`),
		nil,
		"reward-claim-sender-address",
		"",
	)
	if err == nil {
		t.Fatalf("expected error for quoted comma name in strict comma format")
	}
}
