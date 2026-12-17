package executorrun

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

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
		{"missing outcome", func(r *receiptReport) { delete(r.Outcomes, id) }},
		{"charge", func(r *receiptReport) { r.NetworkReceipt.DAFee = (*hexutil.Big)(big.NewInt(6)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := receiptReport{Record: journal, NetworkReceipt: &metisrpc.FeeReceipt{TransactionHash: hash, BlockHash: block, DAFee: (*hexutil.Big)(big.NewInt(5)), TotalNetworkFee: (*hexutil.Big)(big.NewInt(15))}, Outcomes: map[common.Hash]*big.Int{id: big.NewInt(1)}}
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
