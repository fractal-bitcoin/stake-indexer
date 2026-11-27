package indexer

import (
	"strconv"
	"testing"

	"stake_indexer/conf"
	pgdb "stake_indexer/internal/component/pg"
	protocolparser "stake_indexer/internal/parser/protocol"
)

func TestResolveBusinessInvalidFlags_StakeRequiresRegisteredIndexer(t *testing.T) {
	m := NewManager(conf.DefaultConfig())
	tx, payload := buildValidStakeTxAndPayload(t, "12:3")

	flags, err := m.resolveBusinessInvalidFlags(100, tx, payload)
	if err != nil {
		t.Fatal(err)
	}
	if flags != BizInvalidStakeRule {
		t.Fatalf("stake with unregistered indexer should be invalid, got flags=%d", flags)
	}
}

func TestResolveBusinessInvalidFlags_StakeAcceptsRegisteredIndexer(t *testing.T) {
	m := NewManager(conf.DefaultConfig())
	appendRegisteredIndexer(m, "12:3")
	tx, payload := buildValidStakeTxAndPayload(t, "12:3")

	flags, err := m.resolveBusinessInvalidFlags(100, tx, payload)
	if err != nil {
		t.Fatal(err)
	}
	if flags != BizInvalidNone {
		t.Fatalf("stake with registered indexer should be valid, got flags=%d", flags)
	}
}

func TestStakeBindingAcceptsServiceAddressTypes(t *testing.T) {
	const pubKeyHex = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	for code := 1; code <= 8; code++ {
		addressType := strconv.Itoa(code)
		t.Run(addressType, func(t *testing.T) {
			m := NewManager(conf.DefaultConfig())
			appendRegisteredIndexer(m, "12:3")
			tx, payload := buildValidStakeTxAndPayload(t, "12:3")
			payload.Fields[protocolparser.OpFieldAddressType] = addressType
			// Use the matching output for each type so rejection tests the type
			// restriction, rather than a mismatched derived stake address.
			stakeAddress, err := protocolparser.DeriveStakeAddress("12:3", pubKeyHex, addressType, nil)
			if err != nil {
				t.Fatal(err)
			}
			tx.Outputs[0].AddressKey = stakeAddress
			wantFlags := BizInvalidStakeRule
			if code != 1 {
				wantFlags = BizInvalidNone
			}
			flags, err := m.resolveFastBlockBusinessInvalidFlags(100, tx, payload)
			if err != nil || flags != wantFlags {
				t.Fatalf("block validation flags=%d err=%v, want flags=%d", flags, err, wantFlags)
			}
			deps := managerMempoolSyncDeps{m: m, tipHeight: 100}
			flags, err = deps.ResolveBusinessInvalidFlags(100, tx, payload)
			if err != nil || flags != wantFlags {
				t.Fatalf("mempool validation flags=%d err=%v, want flags=%d", flags, err, wantFlags)
			}
			binding, ok, err := deps.ValidateStakeBinding(tx, payload)
			if err != nil || ok != (code != 1) || (binding != nil) != (code != 1) {
				t.Fatalf("mempool binding=%+v ok=%v err=%v", binding, ok, err)
			}
			if err := m.handleStakeBindTxWithPayload(100, tx, payload); err != nil {
				t.Fatal(err)
			}
			if code == 1 {
				if len(m.WaitForUpsert.StakeBindingList) != 0 || len(m.stakeAddrToIndexer) != 0 {
					t.Fatal("unsupported address type staged or cached a stake binding")
				}
			} else {
				userAddress, err := protocolparser.DeriveAddressFromPubKeyAndType(pubKeyHex, addressType, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(m.WaitForUpsert.StakeBindingList) != 1 {
					t.Fatalf("expected one binding: %+v", m.WaitForUpsert.StakeBindingList)
				}
				got := m.WaitForUpsert.StakeBindingList[0]
				if got.AddressType != addressType || got.UserAddress != userAddress || got.StakeAddress != stakeAddress {
					t.Fatalf("type %s binding identity changed: %+v", addressType, got)
				}
				m.StageStakeBalanceDeltas(map[string]int64{stakeAddress: 1000})
				if got := m.indexerToAddrStakeAmount["12:3"][userAddress]; got != 1000 {
					t.Fatalf("type %s stake weight = %d, want 1000", addressType, got)
				}
			}
		})
	}
}

func TestStakeBindingRejectsInvalidAddressTypes(t *testing.T) {
	for _, addressType := range []string{"", "0", "9", "-1", "invalid"} {
		t.Run(addressType, func(t *testing.T) {
			m := NewManager(conf.DefaultConfig())
			appendRegisteredIndexer(m, "12:3")
			tx, payload := buildValidStakeTxAndPayload(t, "12:3")
			payload.Fields[protocolparser.OpFieldAddressType] = addressType
			for name, resolve := range map[string]func(uint32, *protocolparser.TxSnapshot, *protocolparser.OpReturnPayload) (uint64, error){
				"block":   m.resolveFastBlockBusinessInvalidFlags,
				"mempool": (managerMempoolSyncDeps{m: m, tipHeight: 100}).ResolveBusinessInvalidFlags,
			} {
				flags, err := resolve(100, tx, payload)
				if err != nil || flags != BizInvalidStakeRule {
					t.Fatalf("%s invalid type %q flags=%d err=%v", name, addressType, flags, err)
				}
			}
		})
	}
}

func appendRegisteredIndexer(m *Manager, indexerID string) {
	m.WaitForUpsert.StakeIndexerRegisterList = append(m.WaitForUpsert.StakeIndexerRegisterList, pgdb.StakeIndexerRegister{
		IndexerID:   indexerID,
		UserAddress: "owner-address",
	})
}

func buildValidStakeTxAndPayload(t *testing.T, indexerID string) (*protocolparser.TxSnapshot, *protocolparser.OpReturnPayload) {
	t.Helper()

	const pubKeyHex = "79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798"
	const addressType = "8"

	stakeAddress, err := protocolparser.DeriveStakeAddress(indexerID, pubKeyHex, addressType, nil)
	if err != nil {
		t.Fatalf("derive stake address failed: %v", err)
	}

	tx := &protocolparser.TxSnapshot{
		TxID:  "stake-tx-1",
		TxIdx: 1,
		Outputs: []protocolparser.OutputSnapshot{
			{OutputIdx: 0, Satoshi: 1000, AddressKey: stakeAddress},
		},
	}
	payload := &protocolparser.OpReturnPayload{
		Tag: protocolparser.TagStake,
		Fields: map[string]string{
			protocolparser.OpFieldIndexerID:   indexerID,
			protocolparser.OpFieldActorPubKey: pubKeyHex,
			protocolparser.OpFieldAddressType: addressType,
		},
	}

	return tx, payload
}
