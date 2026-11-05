package fast

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	pgdb "stake_indexer/internal/component/pg"
	protocolparser "stake_indexer/internal/parser/protocol"
	"stake_indexer/model"
)

type textBlockDeps struct {
	BlockDeps
	validationErr error
	validated     []string
	claims        []string
	events        []pgdb.FIP101InscriptionEvent
}

func (d *textBlockDeps) FillTxInputAddresses(*protocolparser.TxSnapshot, *model.Block) {}
func (d *textBlockDeps) ResolveBusinessInvalidFlags(_ uint32, tx *protocolparser.TxSnapshot, _ *protocolparser.OpReturnPayload) (uint64, error) {
	d.validated = append(d.validated, tx.TxID)
	if d.validationErr != nil {
		return BizInvalidNone, d.validationErr
	}
	if tx.TxID == "business-invalid" {
		return BizInvalidClaimRule, nil
	}
	return BizInvalidNone, nil
}
func (d *textBlockDeps) HandleClaimedRewardTx(_ uint32, tx *protocolparser.TxSnapshot, _ *protocolparser.OpReturnPayload) error {
	d.claims = append(d.claims, tx.TxID)
	return nil
}
func (d *textBlockDeps) AppendFIP101InscriptionEvent(event pgdb.FIP101InscriptionEvent) {
	d.events = append(d.events, event)
}

func textClaimTx(t *testing.T, id, suffix string) *model.Tx {
	t.Helper()
	script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte("FIP-101:claim_reward:100:2" + suffix)).Script()
	if err != nil {
		t.Fatal(err)
	}
	return &model.Tx{TxIdHex: id, TxOuts: []*model.TxOut{{PkScript: script}}}
}

func textInscriptionTx(t *testing.T, id, body string) *model.Tx {
	t.Helper()
	pub, err := hex.DecodeString("79be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")
	if err != nil {
		t.Fatal(err)
	}
	script, err := txscript.NewScriptBuilder().AddData(pub).
		AddOp(txscript.OP_CHECKSIGVERIFY).AddOp(txscript.OP_2).
		AddOp(txscript.OP_FALSE).AddOp(txscript.OP_IF).AddData([]byte("ord")).
		AddOp(txscript.OP_1).AddData([]byte("text/plain;charset=utf-8")).
		AddOp(txscript.OP_0).AddData([]byte(body)).AddOp(txscript.OP_ENDIF).Script()
	if err != nil {
		t.Fatal(err)
	}
	var witness bytes.Buffer
	if err := wire.WriteVarInt(&witness, 0, 3); err != nil {
		t.Fatal(err)
	}
	for _, item := range [][]byte{make([]byte, 64), script, make([]byte, 33)} {
		if err := wire.WriteVarBytes(&witness, 0, item); err != nil {
			t.Fatal(err)
		}
	}
	return &model.Tx{TxIdHex: id, TxIns: []*model.TxIn{{ScriptWitness: witness.Bytes()}}}
}

func TestHandleBlockSkipsUnsafeProtocolAndContinues(t *testing.T) {
	d := &textBlockDeps{}
	block := &model.Block{Height: 100, Txs: []*model.Tx{
		textClaimTx(t, "nul-opreturn", ",\x00"),
		textClaimTx(t, "invalid-utf8-opreturn", ",\xff"),
		textInscriptionTx(t, "nul-stake", "fip101,1,stake,100:2\x00"),
		textInscriptionTx(t, "nul-commission", "fip101,1,commission_rate,100:2\x00,900"),
		textInscriptionTx(t, "nul-register", "fip101,1,register_indexer,1000,bc1qnlvzhv535uzq2t0jtfkfjfhs4jtaycrln2tetn,"+strings.Repeat("A", 64)+"\x00"),
		textClaimTx(t, "valid-claim", ""),
		textClaimTx(t, "business-invalid", ""),
	}}
	if err := HandleBlockByDeps(d, block); err != nil {
		t.Fatal(err)
	}
	if len(d.validated) != 2 || d.validated[0] != "valid-claim" || d.validated[1] != "business-invalid" {
		t.Fatalf("unsafe protocols reached business validation: %v", d.validated)
	}
	if len(d.claims) != 1 || d.claims[0] != "valid-claim" {
		t.Fatalf("unexpected claims: %v", d.claims)
	}
	if len(d.events) != 2 || d.events[0].TxID != "valid-claim" || d.events[0].TxIdx != 5 || d.events[1].BizInvalidFlags != BizInvalidClaimRule {
		t.Fatalf("safe events including business-invalid ones must be retained: %#v", d.events)
	}
	if len(block.Txs) != 7 {
		t.Fatal("Bitcoin transactions must remain in the block")
	}
	if err := HandleBlockByDeps(d, &model.Block{Height: 101, Txs: []*model.Tx{textClaimTx(t, "next-block", "")}}); err != nil {
		t.Fatal(err)
	}
	if len(d.events) != 3 || d.events[2].TxID != "next-block" || d.events[2].Height != 101 {
		t.Fatalf("next block did not produce its event: %#v", d.events)
	}
}

func TestHandleBlockRecognizesSafeInscription(t *testing.T) {
	// Validate the inscription fixture and ensure safe business-invalid CSV is retained.
	d := &textBlockDeps{}
	tx := textInscriptionTx(t, "business-invalid", "fip101,1,stake,100:2")
	if err := HandleBlockByDeps(d, &model.Block{Height: 100, Txs: []*model.Tx{tx}}); err != nil {
		t.Fatal(err)
	}
	if len(d.events) != 1 || d.events[0].IndexerID != "100:2" {
		t.Fatalf("safe inscription was not recognized: %#v", d.events)
	}
}

func TestHandleBlockAbortsOnValidationQueryFailure(t *testing.T) {
	queryErr := errors.New("query unavailable")
	d := &textBlockDeps{validationErr: queryErr}
	block := &model.Block{Height: 100, Txs: []*model.Tx{
		textClaimTx(t, "query-failed", ""),
		textClaimTx(t, "must-not-run", ""),
	}}
	if err := HandleBlockByDeps(d, block); !errors.Is(err, queryErr) {
		t.Fatalf("query error not propagated: %v", err)
	}
	if len(d.validated) != 1 || len(d.claims) != 0 || len(d.events) != 0 {
		t.Fatal("query failure must stop processing without recording an invalid event")
	}
}
