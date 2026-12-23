package execution

import (
	"context"

	"github.com/metisl2/metis/protocol"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// OriginStatement authenticates the execution change made by the parent projection.
type OriginStatement struct {
	ExecutionGas                               uint64
	StateGas                                   int64
	ProtocolVersion                            protocol.ProtocolVersion
	PreRoot, OriginStorageRoot                 common.Hash
	ChainID, Number, Slot, Timestamp, GasLimit uint64
	BaseFee                                    *hexutil.Big
	Coinbase                                   common.Address

	Projection hexutil.Bytes
	PostRoot   common.Hash
}
type OriginInterval struct {
	Public       OriginStatement
	Nodes, Codes []hexutil.Bytes
}

func OriginTransition(ctx context.Context, chain core.ChainContext, db *state.StateDB, parent, header *types.Header, frozen NormalContext) (*OriginInterval, error) {
	block := core.NewEVMBlockContext(header, chain, &header.Coinbase)
	evm := vm.NewEVM(block, db, chain.Config(), vm.Config{})
	defer evm.Release()
	candidate, err := beforeOrigin(ctx, chain, parent, header, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	fresh, witness, root, err := intervalState(db, evm.GetRules(), header, chain)
	if err != nil {
		return nil, err
	}
	defer fresh.StopPrefetcher()
	system := vm.NewEVM(block, fresh, chain.Config(), vm.Config{})
	defer system.Release()
	candidate.postState = fresh
	originRoot := fresh.GetStorageRoot(frozen.Origin)
	gas, err := candidate.applyOrigin(system, frozen)
	if err != nil {
		return nil, err
	}
	post := fresh.IntermediateRoot(system.GetRules())
	if err := fresh.Error(); err != nil {
		return nil, err
	}
	return &OriginInterval{
		Public: OriginStatement{
			ExecutionGas: gas.UsedExecutionGas, StateGas: gas.UsedStateGas,
			ProtocolVersion: frozen.Schedule.VersionAt(header.Time), PreRoot: root, OriginStorageRoot: originRoot,
			ChainID: chain.Config().ChainID.Uint64(), Number: header.Number.Uint64(), Slot: *header.SlotNumber,
			Timestamp: header.Time, GasLimit: header.GasLimit, BaseFee: (*hexutil.Big)(header.BaseFee),
			Coinbase: header.Coinbase, Projection: frozen.ParentProjection, PostRoot: post,
		},
		Nodes: witnessPreimages(witness.State), Codes: witnessPreimages(witness.Codes),
	}, nil
}
