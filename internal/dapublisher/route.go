// Package dapublisher publishes frozen Blob positions and reconciles durable sender journals.
package dapublisher

import (
	"context"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"

	"github.com/metisl2/metis/da"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/internal/l1sync"
)

type settlementView struct {
	Head      *types.Header
	Chain     *params.ChainConfig
	FromBlock uint64
	da.SettlementTarget
	Network                               common.Hash
	Execution                             string
	Implementation                        common.Address
	ProxyCodeHash, ImplementationCodeHash common.Hash
}

func readSettlementView(ctx context.Context, route string, img *genesis.Image) (settlementView, error) {
	cut, err := l1sync.ReadCanonicalSettlement(ctx, route, img)
	if err != nil {
		return settlementView{}, err
	}
	return settlementView{
		Chain: img.SourceAuthority().Chain, Head: cut.ExecutionHead, FromBlock: cut.FromBlock, SettlementTarget: cut.Target(),
		Network: cut.Network, Execution: cut.Execution, Implementation: cut.Implementation,
		ProxyCodeHash: cut.ProxyCodeHash, ImplementationCodeHash: cut.ImplementationCodeHash,
	}, nil
}
