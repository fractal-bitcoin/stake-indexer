package rollback

import (
	"bytes"
	"testing"

	"stake_indexer/model"
)

func TestPersistIndexerBlockArtifactsUndoRestoresOnlyPreexistingOutputs(t *testing.T) {
	previousStage := stagedIndexerBlocks
	stagedIndexerBlocks = nil
	t.Cleanup(func() { stagedIndexerBlocks = previousStage })

	const height = 100
	createdAndSpent := &model.TxoData{BlockHeight: height, Satoshi: 10}
	// This also covers a previous block in the same uncommitted batch: it must
	// still be restored when rolling back only the spending block.
	previousBlockOutput := &model.TxoData{BlockHeight: height - 1, Satoshi: 20}
	olderOutput := &model.TxoData{BlockHeight: height - 10, Satoshi: 30}
	unspentOutput := &model.TxoData{BlockHeight: height, Satoshi: 40}
	block := &model.Block{
		Height: height,
		Txs:    []*model.Tx{{}},
		ParseData: &model.ProcessBlock{
			NewUtxoDataMap: map[string]*model.TxoData{"unspent": unspentOutput},
			SpentUtxoDataMap: map[string]*model.TxoData{
				"same-block": createdAndSpent,
				"previous":   previousBlockOutput,
				"older":      olderOutput,
				"nil":        nil,
			},
		},
	}
	if err := PersistIndexerBlockArtifacts(block); err != nil {
		t.Fatal(err)
	}
	staged, err := BuildStagedBlockMapForRange(height, height)
	if err != nil {
		t.Fatal(err)
	}
	undo := staged[height]
	if len(undo.UndoSpent) != 2 {
		t.Fatalf("restored output count = %d, want 2", len(undo.UndoSpent))
	}
	for outpoint, want := range encodeUndoMap(map[string]*model.TxoData{
		"previous": previousBlockOutput, "older": olderOutput,
	}) {
		if !bytes.Equal(undo.UndoSpent[outpoint], want) {
			t.Fatalf("preexisting output %q not preserved", outpoint)
		}
	}
	if len(undo.UndoNew) != 1 || len(undo.UndoNew["unspent"]) == 0 {
		t.Fatal("new unspent output must still be deleted on rollback")
	}
	if block.ParseData.SpentUtxoDataMap["same-block"] != createdAndSpent {
		t.Fatal("same-block input data must remain available for business processing")
	}
}
