package protocolparser

import (
	"bytes"
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"stake_indexer/model"
)

func TestParseProtocolTxLocatesTapScriptWithAnnex(t *testing.T) {
	pub, err := hex.DecodeString("79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	if err != nil {
		t.Fatal(err)
	}
	const body = "fip101,1,stake,100:2"
	script, err := txscript.NewScriptBuilder().AddData(pub).
		AddOp(txscript.OP_CHECKSIGVERIFY).AddOp(txscript.OP_8).
		AddOp(txscript.OP_FALSE).AddOp(txscript.OP_IF).AddData([]byte("ord")).
		AddOp(txscript.OP_1).AddData([]byte("text/plain;charset=utf-8")).
		AddOp(txscript.OP_0).AddData([]byte(body)).AddOp(txscript.OP_ENDIF).Script()
	if err != nil {
		t.Fatal(err)
	}
	actor, err := DeriveAddressFromPubKeyAndType(hex.EncodeToString(pub), "8", nil)
	if err != nil {
		t.Fatal(err)
	}
	signature := make([]byte, 64)
	control := append([]byte{0xc0}, pub...)
	for _, tc := range []struct {
		name       string
		witness    [][]byte
		wantParsed bool
	}{
		{"without annex", [][]byte{signature, script, control}, true},
		{"with annex", [][]byte{signature, script, control, {0x50, 0x01, 0x02}}, true},
		{"tag-only annex", [][]byte{signature, script, control, {0x50}}, true},
		{"empty final item", [][]byte{signature, script, {}}, true},
		{"non-annex final item", [][]byte{signature, script, {0x51}}, true},
		{"key-path with annex", [][]byte{signature, {0x50}}, false},
		// A key-path signature that resembles an inscription must not be
		// mistaken for tapscript merely because an annex follows it.
		{"candidate followed only by annex", [][]byte{script, {0x50}}, false},
		{"single annex-tagged item", [][]byte{{0x50}}, false},
		{"single inscription-like item", [][]byte{script}, false},
		{"empty witness", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var encoded bytes.Buffer
			if err := wire.WriteVarInt(&encoded, 0, uint64(len(tc.witness))); err != nil {
				t.Fatal(err)
			}
			for _, item := range tc.witness {
				if err := wire.WriteVarBytes(&encoded, 0, item); err != nil {
					t.Fatal(err)
				}
			}
			tx := &model.Tx{TxIdHex: "annex-fixture", TxIns: []*model.TxIn{{ScriptWitness: encoded.Bytes()}}}
			parsed, err := ParseProtocolTxFromModelTx(tx, 1, 100)
			if err != nil || (parsed != nil) != tc.wantParsed {
				t.Fatalf("parsed=%v err=%v, want parsed=%v", parsed, err, tc.wantParsed)
			}
			if parsed != nil && (parsed.Payload.Tag != TagStake || parsed.Payload.Get(OpFieldActorAddr) != actor || parsed.Payload.Get(OpFieldAddressType) != "8" || parsed.Event.InscriptionContent != body) {
				t.Fatalf("annex handling changed protocol identity or content: %#v", parsed)
			}
		})
	}
}

func TestExtractActorPubKeyAndAddressTypeFromTapScript_ValidPrefix(t *testing.T) {
	pub := make([]byte, 32)
	for i := range pub {
		pub[i] = byte(i + 1)
	}

	script, err := txscript.NewScriptBuilder().
		AddData(pub).
		AddOp(txscript.OP_CHECKSIGVERIFY).
		AddOp(txscript.OP_6).
		AddOp(txscript.OP_FALSE).
		AddOp(txscript.OP_IF).
		AddData([]byte("ord")).
		AddOp(txscript.OP_ENDIF).
		Script()
	if err != nil {
		t.Fatalf("build script failed: %v", err)
	}

	gotPub, gotType, ok := extractActorPubKeyAndAddressTypeFromTapScript(script)
	if !ok {
		t.Fatalf("expected valid script prefix")
	}
	if !bytes.Equal(gotPub, pub) {
		t.Fatalf("unexpected pubkey")
	}
	if gotType != "6" {
		t.Fatalf("unexpected address type: %s", gotType)
	}
}

func TestExtractActorPubKeyAndAddressTypeFromTapScript_RejectLegacyChecksig(t *testing.T) {
	pub := make([]byte, 32)
	script, err := txscript.NewScriptBuilder().
		AddData(pub).
		AddOp(txscript.OP_CHECKSIG).
		AddOp(txscript.OP_1).
		Script()
	if err != nil {
		t.Fatalf("build script failed: %v", err)
	}

	if _, _, ok := extractActorPubKeyAndAddressTypeFromTapScript(script); ok {
		t.Fatalf("expected legacy CHECKSIG prefix to be rejected")
	}
}

func TestExtractActorPubKeyAndAddressTypeFromTapScript_RejectPushData1(t *testing.T) {
	pub := make([]byte, 32)
	script := make([]byte, 0, 36)
	script = append(script, txscript.OP_DATA_32)
	script = append(script, pub...)
	script = append(script, txscript.OP_CHECKSIGVERIFY)
	script = append(script, txscript.OP_DATA_1, 0x01)

	if _, _, ok := extractActorPubKeyAndAddressTypeFromTapScript(script); ok {
		t.Fatalf("expected PUSHDATA(0x01) prefix to be rejected")
	}
}

func TestExtractActorPubKeyAndAddressTypeFromTapScript_RejectOutOfRangeType(t *testing.T) {
	pub := make([]byte, 32)
	script, err := txscript.NewScriptBuilder().
		AddData(pub).
		AddOp(txscript.OP_CHECKSIGVERIFY).
		AddOp(txscript.OP_9).
		Script()
	if err != nil {
		t.Fatalf("build script failed: %v", err)
	}

	if _, _, ok := extractActorPubKeyAndAddressTypeFromTapScript(script); ok {
		t.Fatalf("expected OP_9 prefix to be rejected")
	}
}
