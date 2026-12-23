package execution

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/metisl2/metis/protocol"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

var ErrInvalidTransactionPrefix = errors.New("invalid transaction prefix length")

// IntervalPublic is independently reproduced by the Rust STF and geth.
type IntervalPublic struct {
	ProtocolVersion                                                             protocol.ProtocolVersion
	PreRoot                                                                     common.Hash
	ChainID, Number, Slot, Timestamp, GasLimit, BaseFee, ExcessBlobGas, DAPrice uint64
	Coinbase, Treasury, OperationsVault                                         common.Address
	PostRoot                                                                    common.Hash
	Results                                                                     []TransactionResult
	ExecutionGas, StateGas                                                      uint64
}
type TransactionResult struct {
	TxHash, PostRoot, ReceiptHash common.Hash
	Success                       bool
	GasUsed, CumulativeGasUsed    uint64
}
type TransactionInterval struct {
	Public       IntervalPublic
	Transactions []hexutil.Bytes
	Nodes, Codes []hexutil.Bytes
	Headers      []hexutil.Bytes
	Audit        []IntervalAudit
}

// IntervalAudit contains geth reference values for differential checks outside the guest.
type IntervalAudit struct {
	Before, After map[common.Address]*hexutil.Big
	Receipt       hexutil.Bytes
}

// TransactionPrefix materializes the post-BeginNormal state inside the
// request's disposable witness database. It collects trie nodes relative to
// that root and executes through the same fee and receipt path as the block.
func TransactionPrefix(ctx context.Context, chain Chain, db *state.StateDB, parent, header *types.Header, frozen NormalContext, txs types.Transactions, receipts types.Receipts) (*TransactionInterval, error) {
	if !header.BaseFee.IsUint64() {
		return nil, errors.New("interval base fee exceeds uint64")
	}
	db, err := OpenIntervalState(ctx, parent.Root, db)
	if err != nil {
		return nil, err
	}
	block := core.NewEVMBlockContext(header, chain, &header.Coinbase)
	missingBlockHash := trackMissingBlockHash(&block, chain.GenesisHeight())
	evm := vm.NewEVM(block, db, chain.Config(), vm.Config{})
	defer evm.Release()
	defer context.AfterFunc(ctx, evm.Cancel)()
	candidate, err := BeginNormal(ctx, chain, parent, header, db, evm, frozen)
	if err != nil {
		return nil, err
	}
	rules := evm.GetRules()
	headers := &witnessHeaders{chain: chain, genesis: chain.GenesisHeight()}
	fresh, witness, root, err := intervalState(db, rules, header, headers)
	if err != nil {
		return nil, err
	}
	defer fresh.StopPrefetcher()
	userEVM := vm.NewEVM(block, fresh, chain.Config(), vm.Config{})
	defer userEVM.Release()
	defer context.AfterFunc(ctx, userEVM.Cancel)()
	candidate.postState = fresh
	out := &TransactionInterval{Public: IntervalPublic{
		ProtocolVersion: frozen.Schedule.VersionAt(header.Time), PreRoot: root,
		ChainID: chain.Config().ChainID.Uint64(), Number: header.Number.Uint64(), Slot: *header.SlotNumber,
		Timestamp: header.Time, GasLimit: header.GasLimit, BaseFee: header.BaseFee.Uint64(),
		ExcessBlobGas: *header.ExcessBlobGas, DAPrice: frozen.Price.Uint64(),
		Coinbase: header.Coinbase, Treasury: frozen.Treasury, OperationsVault: frozen.OperationsVault,
	}}
	if err := out.replayPrefix(ctx, candidate, userEVM, frozen.Fees, headers, missingBlockHash, txs, receipts); err != nil {
		return nil, err
	}
	out.Nodes = witnessPreimages(witness.State)
	out.Codes = witnessPreimages(witness.Codes)
	if err := headers.finish(witness); err != nil {
		return nil, err
	}
	out.Headers = make([]hexutil.Bytes, 0, len(witness.Headers))
	for _, h := range witness.Headers {
		raw, err := rlp.EncodeToBytes(h)
		if err != nil {
			return nil, err
		}
		out.Headers = append(out.Headers, raw)
	}
	return out, nil
}

func (out *TransactionInterval) replayPrefix(ctx context.Context, candidate *Candidate, evm *vm.EVM, fees Fees, headers *witnessHeaders, missingBlockHash func() error, txs types.Transactions, receipts types.Receipts) error {
	fresh, header := candidate.postState, candidate.Header
	pool := core.NewGasPool(header.GasLimit)
	signer := types.MakeSigner(evm.ChainConfig(), header.Number, header.Time)
	for i, tx := range txs {
		from, err := types.Sender(signer, tx)
		if err != nil {
			return err
		}
		addresses := [4]common.Address{from, header.Coinbase, fees.Treasury, fees.OperationsVault}
		before := intervalBalances(fresh, addresses)

		err = candidate.replayTransaction(ctx, evm, signer, tx, fees, pool, i, receipts[i], nil)
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if lookupErr := missingBlockHash(); lookupErr != nil {
			return lookupErr
		}
		if headers.err != nil {
			return headers.err
		}
		if err != nil {
			return err
		}
		receipt := candidate.Receipts[i]
		encoded, err := receipt.MarshalBinary()
		if err != nil {
			return err
		}
		raw, err := tx.MarshalBinary()
		if err != nil {
			return err
		}
		post, err := prefixStateRoot(fresh, evm.GetRules(), i+1 == len(txs))
		if err != nil {
			return err
		}
		out.Transactions = append(out.Transactions, raw)
		out.Audit = append(out.Audit, IntervalAudit{Before: before, After: intervalBalances(fresh, addresses), Receipt: encoded})
		out.Public.Results = append(out.Public.Results, TransactionResult{
			TxHash: tx.Hash(), PostRoot: post, ReceiptHash: crypto.Keccak256Hash(encoded),
			Success: receipt.Status == types.ReceiptStatusSuccessful,
			GasUsed: receipt.GasUsed, CumulativeGasUsed: receipt.CumulativeGasUsed,
		})
		out.Public.PostRoot = post
	}
	if err := fresh.Error(); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	out.Public.ExecutionGas, out.Public.StateGas = pool.CumulativeExecution(), pool.CumulativeState()
	return nil
}

func intervalBalances(db *state.StateDB, addresses [4]common.Address) map[common.Address]*hexutil.Big {
	values := make(map[common.Address]*hexutil.Big, len(addresses))
	for _, addr := range addresses {
		values[addr] = (*hexutil.Big)(db.GetBalance(addr).ToBig())
	}
	return values
}

// Materialize the interval start inside the disposable archive database.
// The prefetcher collects reads relative to that root until the final state update.
func intervalState(db *state.StateDB, rules params.Rules, header *types.Header, chain stateless.HeaderReader) (*state.StateDB, *stateless.Witness, common.Hash, error) {
	root, err := db.Commit(rules, header.Number.Uint64())
	if err != nil {
		return nil, nil, common.Hash{}, err
	}
	fresh, err := state.New(root, db.Database())
	if err != nil {
		return nil, nil, common.Hash{}, err
	}
	witness, err := stateless.NewWitness(header, chain, false)
	if err != nil {
		return nil, nil, common.Hash{}, err
	}
	fresh.StartPrefetcher("execution-interval", witness)
	return fresh, witness, root, nil
}

// IntermediateRoot stops geth's witness prefetcher. Finalize a copy until
// the last transaction so later read-only accesses still reach the collector.
func prefixStateRoot(db *state.StateDB, rules params.Rules, last bool) (common.Hash, error) {
	if last {
		return db.IntermediateRoot(rules), db.Error()
	}
	snapshot := db.Copy()
	root := snapshot.IntermediateRoot(rules)
	// A transient deletion may resolve a sibling that the final update never reads.
	maps.Copy(db.Witness().State, snapshot.Witness().State)
	return root, snapshot.Error()
}

func witnessPreimages(values map[string]struct{}) []hexutil.Bytes {
	preimages := make([]hexutil.Bytes, 0, len(values))
	for _, value := range slices.Sorted(maps.Keys(values)) {
		preimages = append(preimages, hexutil.Bytes(value))
	}
	return preimages
}
