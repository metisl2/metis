package rpc

import (
	"context"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

// OutboxBlock identifies the common commit and supplies the header and full
// consensus receipt bytes needed to independently recompute its receipts root.
type OutboxBlock struct {
	Head         protocol.Head `json:"Head"`
	Parent       protocol.Head
	Header       *types.Header
	Receipts     []hexutil.Bytes
	Transactions []hexutil.Bytes
	Requests     [][]byte
}

func (a *nativeAPI) GetOutboxBlock(ctx context.Context, height hexutil.Uint64) (*OutboxBlock, error) {
	node := a.read(ctx)
	h, err := findHead(node, uint64(height))
	if err != nil || h == nil {
		return nil, err
	}
	out := &OutboxBlock{Head: *h}
	if h.H != 0 {
		out.Parent, err = node.InstalledHeadAt(h.H - 1)
		if err != nil {
			return nil, err
		}
	}
	if h.H == 0 || h.ExecutionHash == out.Parent.ExecutionHash {
		return out, nil
	}
	chain := node.ExecutionHistory()
	out.Header = chain.GetHeader(h.ExecutionHash, h.E)
	if out.Header == nil {
		return nil, storage.ErrInstalledHeaderUnavailable
	}
	out.Requests, err = node.ExecutionRequests(h.ExecutionHash)
	if err != nil {
		return nil, err
	}
	receipts, txs, err := chain.BlockReceipts(out.Header)
	if err != nil {
		return nil, err
	}
	out.Transactions = make([]hexutil.Bytes, len(txs))
	for i, tx := range txs {
		out.Transactions[i], err = tx.MarshalBinary()
		if err != nil {
			return nil, err
		}
	}
	out.Receipts = make([]hexutil.Bytes, len(receipts))
	for i, r := range receipts {
		out.Receipts[i], err = r.MarshalBinary()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetOutboxHistoryHeader supplies the consensus commitment and parent link for
// walking back from a finalized Accepted when the primary node is still behind.
func (a *nativeAPI) GetOutboxHistoryHeader(ctx context.Context, height hexutil.Uint64) (*protocol.ResultHeader, error) {
	node := a.read(ctx)
	record, err := node.InstalledReplay(uint64(height))
	if err != nil {
		return nil, err
	}
	return &record.Header, nil
}
