package rpc

import (
	"context"

	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/metisl2/metis/protocol"
)

func heightOrLatest(node historyView, height *hexutil.Uint64) uint64 {
	if height != nil {
		return uint64(*height)
	}
	return node.Head().H
}

// findHead is for methods returning null beyond the installed tip. Preserve
// retention and read errors for every height within the published history.
func findHead(node historyView, target uint64) (*protocol.Head, error) {
	if target > node.Head().H {
		return nil, nil
	}
	head, err := node.InstalledHeadAt(target)
	if err != nil {
		return nil, err
	}
	return &head, nil
}

// Nested Head and head fields carry protocol.Head unchanged. Only the flat
// response adds a lossless JSON-RPC quantity for the consensus height.
type commonHeadResult struct {
	protocol.Head
	Height hexutil.Uint64 `json:"height"`
}

func (a *nativeAPI) GetCommonHead(ctx context.Context, height *hexutil.Uint64) (*commonHeadResult, error) {
	node := a.read(ctx)
	head, err := findHead(node, heightOrLatest(node, height))
	if err != nil || head == nil {
		return nil, err
	}
	return &commonHeadResult{Head: *head, Height: hexutil.Uint64(head.H)}, nil
}
