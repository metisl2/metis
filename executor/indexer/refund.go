package indexer

import (
	"encoding/json"
	"errors"

	"github.com/metisl2/metis/protocol/bridge"

	"github.com/cockroachdb/pebble/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/trie"
)

// RefundCandidate joins the authenticated target receipt to the source envelope
// in this index. Eligibility and the source debit are checked at execution.
func (x *Index) RefundCandidate(id common.Hash) (bridge.RefundCandidate, error) {
	var result bridge.RefundCandidate
	b, err := x.get(append([]byte("bridge/refund/"), id[:]...))
	if err != nil {
		return result, err
	}
	if err = json.Unmarshal(b, &result); err != nil {
		return result, err
	}
	if len(result.EventData) != 2*common.HashLength || result.MessageID != id {
		return result, errors.New("refund event identity mismatch")
	}
	message, err := x.sourceMessage(id)
	if err != nil {
		return result, err
	}
	result.SourceNonce, result.Envelope = message.SourceNonce, message.Envelope
	return result, nil
}

// Check the transaction trie before binding an event to its transaction hash.
// Receipt trie values contain the event bytes but omit transaction hashes.
func indexRefunds(batch *pebble.Batch, header *types.Header, txs types.Transactions, receipts types.Receipts, dispatcher common.Address) (bool, error) {
	if len(txs) != len(receipts) || types.DeriveSha(txs, trie.NewStackTrie(nil)) != header.TxHash {
		return false, errors.Join(errIncompleteBlock, errors.New("source transaction trie mismatch"))
	}
	found := false
	var logIndex uint64
	for i, tx := range txs {
		r := receipts[i] // #nosec G602 -- receipt and transaction lengths are checked against each other above.
		for _, l := range r.Logs {
			at := logIndex
			logIndex++
			if l.Address != dispatcher || len(l.Topics) == 0 || l.Topics[0] != bridge.CancelledEvent {
				continue
			}
			if r.Status != types.ReceiptStatusSuccessful || len(l.Topics) != 2 || len(l.Data) != 2*common.HashLength {
				return false, errors.New("invalid asset cancellation event")
			}
			if _, err := bridge.DecodeOutcome(l.Topics[0], l.Data); err != nil {
				return false, err
			}
			id := l.Topics[1]
			c := bridge.RefundCandidate{MessageID: id, Dispatcher: l.Address, TargetNumber: header.Number.Uint64(), TargetBlockHash: header.Hash(), TransactionIndex: uint64(i), TransactionHash: tx.Hash(), LogIndex: at, EventData: l.Data}
			b, err := json.Marshal(c)
			if err != nil {
				return false, err
			}
			if err = batch.Set(append([]byte("bridge/refund/"), id[:]...), b, nil); err != nil {
				return false, err
			}
			found = true
		}
	}
	return found, nil
}
