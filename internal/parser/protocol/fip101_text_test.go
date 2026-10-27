package protocolparser

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"stake_indexer/model"
)

func TestParseProtocolTxRejectsUnsafeOpReturnText(t *testing.T) {
	for _, prefix := range [][]byte{{txscript.OP_RETURN}, {txscript.OP_FALSE, txscript.OP_RETURN}} {
		for _, suffix := range []string{"\x00", "\xff", "\xc3\x28"} {
			body := "FIP-101:claim_reward:100:2," + suffix
			t.Run(string(prefix)+suffix, func(t *testing.T) {
				script, err := txscript.NewScriptBuilder().AddOps(prefix).AddData([]byte(body)).Script()
				if err != nil {
					t.Fatal(err)
				}
				tx := &model.Tx{TxIdHex: "unsafe-claim", TxOuts: []*model.TxOut{{PkScript: script}}}
				parsed, err := ParseProtocolTxFromModelTx(tx, 1, 100)
				if err != nil || parsed != nil {
					t.Fatalf("unsafe protocol must be ignored without a block error: parsed=%#v err=%v", parsed, err)
				}
			})
		}
	}
}

func TestParseFIP101PayloadFromCSVRejectsUnsafeTextBeforeNormalization(t *testing.T) {
	register := "fip101,1,register_indexer,1000,bc1qnlvzhv535uzq2t0jtfkfjfhs4jtaycrln2tetn,"
	tests := map[string]string{
		"stake indexer NUL":                  "fip101,1,stake,100:2\x00",
		"commission indexer NUL":             "fip101,1,commission_rate,100:2\x00,900",
		"proof indexer NUL":                  "fip101,1,submit_proof,100:2\x00,123," + strings.Repeat("ab", 32),
		"NUL beyond truncated name":          register + strings.Repeat("A", 64) + "\x00",
		"invalid UTF8 beyond truncated name": register + strings.Repeat("A", 64) + "\xff",
	}
	for name, body := range tests {
		t.Run(name, func(t *testing.T) {
			payload, content, err := ParseFIP101PayloadFromCSV([]byte(body), make([]byte, 32), "actor", "2")
			if err == nil || payload != nil || content != nil {
				t.Fatalf("unsafe CSV must be rejected before fields are normalized: payload=%#v content=%q err=%v", payload, content, err)
			}
		})
	}
}

func TestParseProtocolTxPreservesSafeOpReturnText(t *testing.T) {
	// Non-ASCII UTF-8 and literal backslash escapes are not NUL bytes.
	for _, body := range []string{"FIP-101:claim_reward:100:2,\u8282\u70b9", `FIP-101:claim_reward:100:2,\x00`} {
		t.Run(body, func(t *testing.T) {
			script, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData([]byte(body)).Script()
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := ParseProtocolTxFromModelTx(&model.Tx{TxIdHex: "safe", TxOuts: []*model.TxOut{{PkScript: script}}}, 2, 100)
			if err != nil || parsed == nil || parsed.Event.InscriptionContent != body {
				t.Fatalf("safe original content must be preserved: parsed=%#v err=%v", parsed, err)
			}
		})
	}
}
