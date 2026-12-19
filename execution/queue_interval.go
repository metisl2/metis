package execution

import (
	"context"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"

	"github.com/metisl2/metis/protocol"
)

type SystemCall struct {
	To            common.Address
	Input, Output hexutil.Bytes
	ExecutionGas  uint64
	StateGas      int64
}
type QueueCall struct {
	SystemCall
	PreRoot, PostRoot common.Hash
}

type QueueInterval struct {
	ProtocolVersion                            protocol.ProtocolVersion
	PreRoot, PostRoot                          common.Hash
	ChainID, Number, Slot, Timestamp, GasLimit uint64
	BaseFee                                    *hexutil.Big
	Coinbase                                   common.Address

	Calls        []QueueCall
	Nodes, Codes []hexutil.Bytes
}

// QueueTransition starts the witness after user transactions and withdrawals.
// The dequeue post-root precedes rewards. Each resolve post-root precedes
// the corresponding native debit and any direct refund.
func QueueTransition(ctx context.Context, chain core.ChainContext, db *state.StateDB, parent, header *types.Header, frozen NormalContext, txs types.Transactions) (*QueueInterval, error) {
	if frozen.AfterTransactions != nil {
		return nil, errors.New("queue replay requires a finalized bid")
	}
	block := core.NewEVMBlockContext(header, chain, &header.Coinbase)
	evm := vm.NewEVM(block, db, chain.Config(), vm.Config{})
	defer evm.Release()
	c, err := BeginNormal(ctx, chain, parent, header, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	if err = c.applyTransactions(evm, txs, frozen.Fees); err != nil {
		return nil, err
	}
	post := uint32(len(txs) + 1) // #nosec G115 -- verified candidate count is bounded by the SSZ transaction list.
	core.ProcessWithdrawals(frozen.Withdrawals, evm, post, c.Accesses)
	fresh, witness, root, err := intervalState(db, evm.GetRules(), header, chain)
	if err != nil {
		return nil, err
	}
	defer fresh.StopPrefetcher()
	system := vm.NewEVM(block, fresh, chain.Config(), vm.Config{})
	defer system.Release()
	c.State = fresh
	out := &QueueInterval{ProtocolVersion: frozen.Schedule.VersionAt(header.Time), PreRoot: root, ChainID: chain.Config().ChainID.Uint64(), Number: header.Number.Uint64(), Slot: *header.SlotNumber, Timestamp: header.Time, GasLimit: header.GasLimit, BaseFee: (*hexutil.Big)(header.BaseFee), Coinbase: header.Coinbase}
	capture := func(evm *vm.EVM, addr common.Address, input []byte, post uint32) ([]byte, vm.GasBudget, error) {
		pre, err := prefixStateRoot(fresh, evm.GetRules(), false)
		if err != nil {
			return nil, vm.GasBudget{}, err
		}
		output, gas, err := c.systemCall(evm, addr, input, post)
		if err != nil {
			return nil, gas, err
		}
		root, err := prefixStateRoot(fresh, evm.GetRules(), false)
		call := SystemCall{To: addr, Input: input, Output: output, ExecutionGas: gas.UsedExecutionGas, StateGas: gas.UsedStateGas}
		out.Calls = append(out.Calls, QueueCall{SystemCall: call, PreRoot: pre, PostRoot: root})
		return output, gas, err
	}
	if err = c.endBlock(system, frozen, post, new(big.Int), capture); err != nil {
		return nil, err
	}
	out.PostRoot = fresh.IntermediateRoot(system.GetRules())
	out.Nodes = witnessPreimages(witness.State)
	out.Codes = witnessPreimages(witness.Codes)
	return out, fresh.Error()
}

type SystemCalls struct {
	Head  protocol.Head
	Calls []SystemCall
}
