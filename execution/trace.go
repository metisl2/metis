package execution

import (
	"bytes"
	"context"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
)

// TransactionTrace selects hooks for an installed transaction and consumes their
// result after the receipt has been verified. Nil hooks replay without tracing.
type TransactionTrace func(index int, tx *types.Transaction) (hooks *tracing.Hooks, finish func() error, err error)

// ReplayTransactions applies the installed user prefix once on disposable state.
func ReplayTransactions(ctx context.Context, chain Chain, db *state.StateDB, parent, header *types.Header, frozen NormalContext, txs types.Transactions, receipts types.Receipts, trace TransactionTrace) (err error) {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	block := core.NewEVMBlockContext(header, chain, &header.Coinbase)
	missingBlockHash := trackMissingBlockHash(&block, chain.GenesisHeight())
	defer func() {
		if lookupErr := missingBlockHash(); lookupErr != nil && context.Cause(ctx) == nil {
			err = lookupErr
		}
	}()
	evm := vm.NewEVM(block, db, chain.Config(), vm.Config{})
	defer evm.Release()
	defer context.AfterFunc(ctx, evm.Cancel)()
	candidate, err := BeginNormal(ctx, chain, parent, header, db, evm, frozen)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	signer := types.MakeSigner(chain.Config(), header.Number, header.Time)
	gas := core.NewGasPool(header.GasLimit)
	for i, tx := range txs {
		if err := candidate.replayTransaction(ctx, evm, signer, tx, frozen.Fees, gas, i, receipts[i], trace); err != nil {
			return err
		}
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return db.Error()
}

func (candidate *Candidate) replayTransaction(ctx context.Context, evm *vm.EVM, signer types.Signer, tx *types.Transaction, fees Fees, gas *core.GasPool, index int, installed *types.Receipt, trace TransactionTrace) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	var hooks *tracing.Hooks
	var finish func() error
	if trace != nil {
		var err error
		hooks, finish, err = trace(index, tx)
		if err != nil {
			return err
		}
	}
	usage, err := candidate.applyReplayTransaction(ctx, evm, signer, tx, fees, gas, index, hooks)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	if err := candidate.postState.Error(); err != nil {
		return err
	}
	got := candidate.Receipts[index]
	a, err := got.MarshalBinary()
	if err != nil {
		return err
	}
	b, err := installed.MarshalBinary()
	if err != nil {
		return err
	}
	if !bytes.Equal(a, b) {
		return fmt.Errorf("trace replay differs from installed transaction receipt at index %d", index)
	}
	hooks.EmitTxEnd(got, usage, nil)
	if finish != nil {
		return finish()
	}
	return nil
}

func (candidate *Candidate) applyReplayTransaction(ctx context.Context, evm *vm.EVM, signer types.Signer, tx *types.Transaction, fees Fees, gas *core.GasPool, index int, hooks *tracing.Hooks) (*tracing.TxGasUsage, error) {
	if hooks == nil {
		return candidate.applyTransaction(evm, signer, tx, fees, gas, index)
	}
	traced := vm.NewEVM(evm.Context, state.NewHookedState(candidate.postState, hooks), evm.ChainConfig(), vm.Config{Tracer: hooks})
	defer traced.Release()
	defer context.AfterFunc(ctx, traced.Cancel)()
	if hooks.OnTxStart != nil {
		from, err := types.Sender(signer, tx)
		if err != nil {
			return nil, err
		}
		hooks.OnTxStart(traced.GetVMContext(), tx, from)
	}
	return candidate.applyTransaction(traced, signer, tx, fees, gas, index)
}

// trackMissingBlockHash distinguishes unavailable local headers from the zero
// hash returned for a query before this instance's execution genesis.
func trackMissingBlockHash(block *vm.BlockContext, genesis uint64) func() error {
	var missing error
	lookup := block.GetHash
	block.GetHash = func(number uint64) common.Hash {
		if number < genesis {
			return common.Hash{}
		}
		hash := lookup(number)
		if hash == (common.Hash{}) && missing == nil {
			missing = blockHashUnavailable(number)
		}
		return hash
	}
	return func() error { return missing }
}

func blockHashUnavailable(number uint64) error {
	return fmt.Errorf("BLOCKHASH ancestor unavailable at execution height %d", number)
}
