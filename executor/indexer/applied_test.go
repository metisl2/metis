package indexer

import (
	"bytes"
	"math/big"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/metisl2/metis/protocol/bridge"
)

func TestAppliedFirstProofRetention(t *testing.T) {
	dir := t.TempDir()
	index, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := common.Address{1}
	asset := bridge.AssetTransfer{MappingCommitment: common.Hash{2}, Amount: big.NewInt(41), Recipient: common.Address{3}, RefundRecipient: common.Address{4}}
	e, err := asset.Envelope(common.Address{5})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"execution", "cancel", "nested"} {
		t.Run(mode, func(t *testing.T) {
			proof, err := bridge.AppliedProof(common.BytesToHash([]byte(mode)), [][]byte{{1}}, [][]byte{{2}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			r := bridge.MessageRange{RootCount: 9, RootProof: proof, StartNonce: 7, Messages: []bridge.Envelope{e}}
			data, err := (bridge.ExecutionBatch{Ranges: []bridge.MessageRange{r}}).Calldata()
			if mode == "cancel" {
				data, err = r.Cancellation()
			}
			if err != nil {
				t.Fatal(err)
			}
			to := dispatcher
			if mode == "nested" {
				to = common.Address{42}
				data = []byte("wallet")
			}
			tx := types.NewTx(&types.LegacyTx{To: &to, Data: data})
			digest := crypto.Keccak256Hash(proof)
			h := &types.Header{Number: big.NewInt(12)}
			event := &types.Log{Address: dispatcher, Topics: []common.Hash{appliedTopic, {31: 9}, {7}}, Data: digest.Bytes()}
			receipts := types.Receipts{{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{event}}}
			batch := index.db.NewBatch()
			defer func() { _ = batch.Close() }()
			if err := indexAppliedProofs(batch, h, types.Transactions{tx}, receipts, dispatcher); err != nil {
				t.Fatal(err)
			}
			if err := batch.Commit(pebble.Sync); err != nil {
				t.Fatal(err)
			}
			if mode == "nested" {
				pending, err := index.MissingAppliedProofs(1)
				if err != nil || len(pending) != 1 || pending[0].Digest != digest || pending[0].Transaction != tx.Hash() || pending[0].Count != 9 {
					t.Fatal(pending, err)
				}
				if err := index.RestoreAppliedProof(digest, proof[1:]); err == nil {
					t.Fatal("accepted truncated proof")
				}
				if err := index.RestoreAppliedProof(digest, proof); err != nil {
					t.Fatal(err)
				}
			}
			if pending, err := index.MissingAppliedProofs(1); err != nil || len(pending) != 0 {
				t.Fatal(pending, err)
			}
			if got, err := index.AppliedProof(digest); err != nil || !bytes.Equal(got, proof) {
				t.Fatal("incorrect first proof", err)
			}
		})
	}
	if err := index.Close(); err != nil {
		t.Fatal(err)
	}
	archived, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = archived.Close() }()
	if pending, err := archived.MissingAppliedProofs(1); err != nil || len(pending) != 0 {
		t.Fatal("unexpected missing proof after reopen", pending, err)
	}
}
