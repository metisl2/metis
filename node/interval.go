package node

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/consensus"
	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/storage"
)

func (n *Node) ReplayOriginTransition(ctx context.Context, b storage.ReplayBundle) (*execution.OriginInterval, error) {
	return replayInterval(ctx, n, b, func(i normalInterval) (*execution.OriginInterval, error) {
		return execution.OriginTransition(ctx, n, i.db, i.parent, i.header, i.frozen)
	})
}

func (n *Node) ReplayQueueTransition(ctx context.Context, b storage.ReplayBundle) (*execution.QueueInterval, error) {
	return replayInterval(ctx, n, b, func(i normalInterval) (*execution.QueueInterval, error) {
		i.frozen.KeyReveals = i.input.KeyReveals
		if _, err := n.round().BeginNormal(ctx, &i.frozen, i.header, *i.header.SlotNumber, i.bid); err != nil {
			return nil, err
		}
		txs, err := i.transactions(len(i.input.Transactions))
		if err != nil {
			return nil, err
		}
		queue, err := execution.QueueTransition(ctx, n, i.db, i.parent, i.header, i.frozen, txs)
		if err == nil && queue.PostRoot != i.executionRoot {
			return nil, errors.New("queue transition differs from signed execution root")
		}
		return queue, err
	})
}

type normalInterval struct {
	executionRoot  common.Hash
	bid            *consensus.BidTerms
	db             *state.StateDB
	parent, header *types.Header
	frozen         execution.NormalContext
	input          *protocol.CandidateInput
}

func (i normalInterval) transactions(count int) (types.Transactions, error) {
	txs := make(types.Transactions, count)
	for j, raw := range i.input.Transactions[:count] {
		txs[j] = new(types.Transaction)
		if err := txs[j].UnmarshalBinary(raw); err != nil {
			return nil, err
		}
	}
	return txs, nil
}

func replayInterval[T any](ctx context.Context, n *Node, b storage.ReplayBundle, export func(normalInterval) (*T, error)) (*T, error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	r, err := protocol.DecodeRecord(b.Record)
	if err != nil {
		return nil, err
	}
	if r.Header.Height != n.head.H+1 || protocol.CommitResult(r.Header.Kind) != protocol.Normal {
		return nil, errors.New("expected next NORMAL")
	}
	b.Record, r, err = n.selectNextRecord(b.Record, r)
	if err != nil {
		return nil, err
	}
	if err := n.working().prepareReplaySource(b.Source, signedPlan(r), n.HaltL1Source); err != nil {
		return nil, err
	}
	defer func() { n.replaySource = nil }()
	expected, err := n.verifyAuctionWitness(ctx, r, b.Witness, nil, nil)
	if err != nil {
		return nil, err
	}
	var input protocol.CandidateInput
	if err = protocol.UnmarshalSSZ(&input, r.OriginalInput); err != nil {
		return nil, err
	}
	frozen := n.frozenExecution()
	frozen.KeyRevealWitnesses = r.KeyRevealWitnesses
	var bid *consensus.BidTerms
	if r.Validator == nil {
		bid = consensus.FixedBid(r.Winner.Bid.SequencerIndex, r.Winner.Bid.Amount)
	}
	parent, h, err := n.round().ProductionHeaders(r.BuildContext(), bid)
	if err != nil {
		return nil, err
	}
	db, err := n.ExecutionChain().StateAtContext(ctx, parent.Root, parent.Number)
	if err != nil {
		return nil, err
	}
	db, err = execution.OpenIntervalState(ctx, parent.Root, db)
	if err != nil {
		return nil, err
	}

	interval, err := export(normalInterval{db: db, parent: parent, header: h, frozen: frozen, executionRoot: expected.ExecutionRoot, bid: bid, input: &input})
	if err != nil {
		return nil, err
	}
	if err := n.importRecord(ctx, b.Record, r, matchReplayHead(expected)); err != nil {
		return nil, err
	}
	return interval, nil
}
