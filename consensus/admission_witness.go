package consensus

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

// Only chain configuration and the engine come from the live chain.
// The current execution parent and all BLOCKHASH reads must open in the Witness.
type admissionHeaders struct {
	core.ChainContext
	head protocol.Head
	disk ethdb.Reader
}

func (h admissionHeaders) CurrentHeader() *types.Header {
	return h.GetHeader(h.head.ExecutionHash, h.head.E)
}

func (h admissionHeaders) GetHeader(hash common.Hash, number uint64) *types.Header {
	return rawdb.ReadHeader(h.disk, hash, number)
}

// Flat reads can succeed even when the independent trie prefetcher failed.
// Before accepting a collected penalty, repeat preparation and admission from
// the joint parent with only the proofs that would be delivered to a verifier.
func (n Round) verifyAdmissionWitness(ctx context.Context, r *protocol.ReplayRecord, check revealCheck, trial *execution.Candidate, next *state.BidState) error {
	encoded, err := n.EncodeWitness(trial.Witness, next)
	if err != nil {
		return err
	}
	headers := func(disk ethdb.Database) core.ChainContext {
		return admissionHeaders{n.Chain, n.Head, disk}
	}
	_, err = n.withWitness(encoded, headers, func(sparse Round) (Successor, error) {
		if sparse.DAPrice() != r.DAGasPrice {
			return Successor{}, ErrDAGasPrice
		}
		sparse.Frozen.TraceSystemCall = nil
		replayed, predicate, _, err := sparse.checkReplayCandidate(ctx, r, check)
		if err != nil {
			return Successor{}, err
		}
		if predicate != InvalidTransaction || replayed.Execution.Failure.Index != trial.Failure.Index || replayed.Execution.Failure.Reason != trial.Failure.Reason {
			return Successor{}, errors.New("admission witness did not reproduce the first failing transaction")
		}
		production, _ := r.Auction()
		bid := production.Winner.Bid
		penalty, err := sparse.Native.ApplyDiscipline(bid.SequencerIndex, bid.Amount, r.Header.Time, protocol.InvalidPayload)
		if err != nil {
			return Successor{}, err
		}
		if penalty.Tree.Root() != next.Tree.Root() {
			return Successor{}, errors.New("admission witness produced different discipline")
		}
		return Successor{Native: penalty}, nil
	})
	return err
}
