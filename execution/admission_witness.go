package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/triedb"
)

// BLOCKHASH follows GetHeader on the supplied chain. Use the locally approved
// chain configuration but resolve every ancestor from the collected witness.
type admissionWitnessChain struct {
	core.ChainContext
	disk ethdb.Reader
}

func (c admissionWitnessChain) GetHeader(hash common.Hash, number uint64) *types.Header {
	return rawdb.ReadHeader(c.disk, hash, number)
}

type admissionPrefix struct {
	source TransactionReader
	end    int
}

func (p admissionPrefix) TransactionCount() (int, error) { return p.end, nil }

func (p admissionPrefix) DecodeTransaction(i int) (*types.Transaction, error) {
	if i < 0 || i >= p.end {
		return nil, errors.New("transaction outside admission witness prefix")
	}
	return p.source.DecodeTransaction(i)
}

// A flat-state read can succeed even when geth's independent MPT prefetcher
// failed to collect its proof. Re-execute through the first failing transaction
// from the collected bytes before an AdmissionFailure can authorize a Result.
func verifyAdmissionWitness(ctx context.Context, chain core.ChainContext, parent, header *types.Header, prefix types.Transactions, frozen NormalContext, witness *stateless.Witness) (*TransactionError, error) {
	disk := witness.MakeHashDB()
	defer func() { _ = disk.Close() }()
	trie := triedb.NewDatabase(disk, triedb.HashDefaults)
	defer func() { _ = trie.Close() }()
	sparse := admissionWitnessChain{chain, disk}
	if sparse.GetHeader(header.ParentHash, parent.Number.Uint64()) == nil {
		return nil, errors.New("missing admission witness parent")
	}
	db, err := state.New(parent.Root, state.NewDatabase(trie, state.NewCodeDB(disk)))
	if err != nil {
		return nil, err
	}
	h := types.CopyHeader(header)
	evm, checkAncestors := candidateEVM(sparse, h, db, frozen.ExecutionGenesis, true)
	defer evm.Release()
	frozen.TraceSystemCall = nil
	if frozen.transactions != nil {
		frozen.transactions = admissionPrefix{frozen.transactions, len(prefix)}
	}
	candidate, err := BeginNormal(ctx, sparse, parent, h, db, evm, frozen)
	if err == nil {
		err = candidate.applyTransactions(evm, prefix, frozen)
	}
	if readErr := errors.Join(db.Error(), checkAncestors(), ctx.Err()); readErr != nil {
		return nil, fmt.Errorf("admission witness: %w", readErr)
	}
	fault, ok := errors.AsType[*TransactionError](err)
	if !ok || !fault.attributable || fault.Index != len(prefix)-1 {
		return nil, errors.Join(errors.New("admission witness did not reproduce the first failing transaction"), err)
	}
	return fault, nil
}
