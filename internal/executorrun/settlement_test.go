package executorrun

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/protocol/bridge"
	metisrpc "github.com/metisl2/metis/rpc"
	"github.com/metisl2/metis/txmanager"
)

func TestQueueSettlementIdentity(t *testing.T) {
	id, hash, block := common.Hash{1}, common.Hash{2}, common.Hash{3}
	journal := txmanager.Record{ID: common.Hash{4}, Intent: txmanager.Intent{Messages: []common.Hash{id}}, Included: &txmanager.Inclusion{Hash: hash, Block: block, ExecutionFee: big.NewInt(10), ActualDAWei: big.NewInt(5)}}
	for _, tc := range []struct {
		name   string
		change func(*receiptReport)
	}{
		{"valid", nil},
		{"transaction", func(r *receiptReport) { r.NetworkReceipt.TransactionHash = common.Hash{9} }},
		{"block", func(r *receiptReport) { r.NetworkReceipt.BlockHash = common.Hash{9} }},
		{"intent", func(r *receiptReport) { r.Record.ID = common.Hash{9} }},
		{"message", func(r *receiptReport) { r.Record.Intent.Messages = []common.Hash{{9}} }},
		{"unknown status", func(r *receiptReport) { r.Statuses[id] = 5 }},
		{"missing status", func(r *receiptReport) { delete(r.Statuses, id) }},
		{"receipt status differs from inclusion", func(r *receiptReport) { r.NetworkReceipt.Status = 1 }},
		{"attribution on reverted payment", func(r *receiptReport) {
			r.Attributed = map[common.Hash]bridge.MessageStatus{id: bridge.StatusSucceeded}
		}},
		{"charge", func(r *receiptReport) { r.NetworkReceipt.DAFee = (*hexutil.Big)(big.NewInt(6)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := receiptReport{Record: journal, NetworkReceipt: &metisrpc.FeeReceipt{TransactionHash: hash, BlockHash: block, DAFee: (*hexutil.Big)(big.NewInt(5)), TotalNetworkFee: (*hexutil.Big)(big.NewInt(15))}, Statuses: map[common.Hash]bridge.MessageStatus{id: bridge.StatusSucceeded}}
			if tc.change != nil {
				tc.change(&saved)
			}
			data, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			_, err = decodeSettlement(data, journal)
			if (err == nil) != (tc.change == nil) {
				t.Fatal("unexpected settlement result", err)
			}
		})
	}
}

func TestExecutionReceiptBinding(t *testing.T) {
	id, tx, block := common.Hash{1}, common.Hash{2}, common.Hash{3}
	var w worker
	w.cfg.Dispatcher = common.Address{1}
	for _, tc := range []struct {
		name string
		edit func(*metisrpc.FeeReceipt, *types.Log)
	}{
		{"valid", nil},
		{"wrong transaction", func(_ *metisrpc.FeeReceipt, l *types.Log) { l.TxHash[0]++ }},
		{"wrong block", func(_ *metisrpc.FeeReceipt, l *types.Log) { l.BlockHash[0]++ }},
		{"wrong position", func(_ *metisrpc.FeeReceipt, l *types.Log) { l.TxIndex++ }},
		{"removed", func(_ *metisrpc.FeeReceipt, l *types.Log) { l.Removed = true }},
		{"reverted", func(r *metisrpc.FeeReceipt, _ *types.Log) { r.Status = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := &types.Log{BlockHash: block, TxHash: tx, TxIndex: 2, Address: w.cfg.Dispatcher, Topics: []common.Hash{bridge.ExecutedEvent, id}}
			r := &metisrpc.FeeReceipt{TransactionHash: tx, BlockHash: block, TransactionIndex: 2, Status: 1, Logs: []*types.Log{event}}
			if tc.edit != nil {
				tc.edit(r, event)
			}
			report := receiptReport{NetworkReceipt: r, Record: txmanager.Record{Intent: txmanager.Intent{Messages: []common.Hash{id}}}}
			outcomes, err := w.executionEvents(&report)
			if tc.edit == nil {
				if err != nil || len(outcomes) != 1 {
					t.Fatal("missing genuine execution", err)
				}
			} else if err == nil {
				t.Fatal("attributed an inconsistent event")
			}
		})
	}
}
