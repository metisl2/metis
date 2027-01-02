package rpc

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"

	"github.com/metisl2/metis/execution"
)

// ReadReceipt reconstructs the wallet receipt at the published execution head.
func ReadReceipt(ctx context.Context, n interface {
	TransactionReceipt(context.Context, common.Hash) (*execution.TransactionReceipt, error)
}, hash common.Hash) (*FeeReceipt, error) {
	r, err := n.TransactionReceipt(ctx, hash)
	if err != nil || r == nil {
		return nil, err
	}
	return walletReceipt(r), nil
}

func walletReceipt(r *execution.TransactionReceipt) *FeeReceipt {
	receipt := r.Receipt
	var contract *common.Address
	if receipt.ContractAddress != (common.Address{}) {
		contract = &receipt.ContractAddress
	}
	logs := receipt.Logs
	if logs == nil {
		logs = []*types.Log{}
	}
	return &FeeReceipt{
		BlockHash: receipt.BlockHash, BlockNumber: hexutil.Uint64(receipt.BlockNumber.Uint64()),
		TransactionHash: receipt.TxHash, TransactionIndex: hexutil.Uint64(receipt.TransactionIndex),
		From: r.From, To: r.To, ContractAddress: contract, Type: hexutil.Uint64(receipt.Type), Status: hexutil.Uint64(receipt.Status),
		GasUsed: hexutil.Uint64(receipt.GasUsed), CumulativeGasUsed: hexutil.Uint64(receipt.CumulativeGasUsed),
		EffectiveGasPrice: (*hexutil.Big)(receipt.EffectiveGasPrice), Logs: logs, LogsBloom: receipt.Bloom,
		DAGasUsed: hexutil.Uint64(r.DAGasUsed), DAGasPrice: hexutil.Uint64(r.DAGasPrice),
		DAFee: (*hexutil.Big)(r.DAFee), TotalNetworkFee: (*hexutil.Big)(r.TotalNetworkFee),
	}
}

// FeeReceipt is the development fork's JSON receipt. The consensus trie uses types.Receipt.
type FeeReceipt struct {
	BlockHash         common.Hash     `json:"blockHash"`
	BlockNumber       hexutil.Uint64  `json:"blockNumber"`
	TransactionHash   common.Hash     `json:"transactionHash"`
	TransactionIndex  hexutil.Uint64  `json:"transactionIndex"`
	From              common.Address  `json:"from"`
	To                *common.Address `json:"to"`
	ContractAddress   *common.Address `json:"contractAddress"`
	Type              hexutil.Uint64  `json:"type"`
	Status            hexutil.Uint64  `json:"status"`
	GasUsed           hexutil.Uint64  `json:"gasUsed"`
	CumulativeGasUsed hexutil.Uint64  `json:"cumulativeGasUsed"`
	EffectiveGasPrice *hexutil.Big    `json:"effectiveGasPrice"`
	Logs              []*types.Log    `json:"logs"`
	LogsBloom         types.Bloom     `json:"logsBloom"`
	DAGasUsed         hexutil.Uint64  `json:"daGasUsed"`
	DAGasPrice        hexutil.Uint64  `json:"daGasPrice"`
	DAFee             *hexutil.Big    `json:"daFee"`
	TotalNetworkFee   *hexutil.Big    `json:"totalNetworkFee"`
}

func (a *ethAPI) GetBlockReceipts(ctx context.Context, ref rpc.BlockNumberOrHash) ([]*FeeReceipt, error) {
	chain := a.read().ExecutionHistory()
	h, err := rpcHeader(chain, ref)
	if err != nil || h == nil {
		return nil, err
	}
	receipts, err := chain.BlockFeeReceipts(ctx, h)
	if err != nil {
		return nil, err
	}
	output := make([]*FeeReceipt, len(receipts))
	for i, receipt := range receipts {
		output[i] = walletReceipt(receipt)
	}
	return output, nil
}
