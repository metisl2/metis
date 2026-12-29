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
		i.frozen.KeyRevealWitnesses = i.material.KeyRevealWitnesses()
		var err error
		i.frozen.KeyReveals, err = i.input.KeyReveals()
		if err != nil {
			return nil, err
		}
		if _, err := n.round().BeginNormal(ctx, &i.frozen, i.header, *i.header.SlotNumber, i.bid); err != nil {
			return nil, err
		}
		queue, err := execution.QueueTransition(ctx, n, i.db, i.parent, i.header, i.frozen, i.input)
		if err == nil && queue.PostRoot != i.executionRoot {
			return nil, errors.New("queue transition differs from signed execution root")
		}
		return queue, err
	})
}

type normalInterval struct {
	material       protocol.SignedRecord
	executionRoot  common.Hash
	bid            *consensus.BidTerms
	db             *state.StateDB
	parent, header *types.Header
	frozen         execution.NormalContext
	input          protocol.CandidateView
}

func replayInterval[T any](ctx context.Context, n *Node, b storage.ReplayBundle, export func(normalInterval) (*T, error)) (*T, error) {
	if n.halted {
		return nil, consensus.ErrSafetyHalt
	}
	m, err := protocol.DecodeSignedRecord(b.Record)
	if err != nil {
		return nil, err
	}
	if m.Header().Height != n.head.H+1 || protocol.CommitResult(m.Header().Kind) != protocol.Normal {
		return nil, errors.New("expected next NORMAL")
	}
	b.Record, m, err = n.selectNextRecord(b.Record, m)
	if err != nil {
		return nil, err
	}
	if err := n.working().prepareReplaySource(b.Source, signedPlan(m), n.HaltL1Source); err != nil {
		return nil, err
	}
	defer func() { n.replaySource = nil }()
	expected, err := n.verifyAuctionWitness(ctx, &m, b.Witness, nil, nil)
	if err != nil {
		return nil, err
	}

	input, err := m.Native().Candidate().View()
	if err != nil {
		return nil, err
	}
	frozen := n.frozenExecution()

	var bid *consensus.BidTerms
	if a, ok := m.Native().Public().Body().Auction(); ok {
		bid = consensus.FixedBid(a.Winner.Bid.SequencerIndex, a.Winner.Bid.Amount)
	}
	parent, h, err := n.round().ProductionHeaders(m.BuildContext(), bid)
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

	interval, err := export(normalInterval{material: m, db: db, parent: parent, header: h, frozen: frozen, executionRoot: expected.ExecutionRoot, bid: bid, input: input})
	if err != nil {
		return nil, err
	}
	if err := n.importRecord(ctx, b.Record, m, matchReplayHead(expected)); err != nil {
		return nil, err
	}
	return interval, nil
}
