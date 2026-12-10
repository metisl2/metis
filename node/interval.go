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
		return execution.OriginTransition(ctx, n, i.db, i.parent, i.header, i.frozen, i.profile)
	})
}

func (n *Node) ReplayQueueTransition(ctx context.Context, b storage.ReplayBundle) (*execution.QueueInterval, error) {
	return replayInterval(ctx, n, b, func(i normalInterval) (*execution.QueueInterval, error) {
		i.frozen.KeyReveals = i.input.KeyReveals
		if _, err := n.round().BeginNormal(&i.frozen, i.header, *i.header.SlotNumber, i.winner, i.input.BidGwei); err != nil {
			return nil, err
		}
		txs, err := i.transactions(len(i.input.Transactions))
		if err != nil {
			return nil, err
		}
		queue, err := execution.QueueTransition(ctx, n, i.db, i.parent, i.header, i.frozen, i.profile, txs)
		if err == nil && queue.PostRoot != i.executionRoot {
			return nil, errors.New("queue transition differs from signed execution root")
		}
		return queue, err
	})
}

type normalInterval struct {
	executionRoot  common.Hash
	winner         uint64
	db             *state.StateDB
	parent, header *types.Header
	frozen         execution.NormalContext
	profile        common.Hash
	input          *protocol.Input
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
	if err := n.prepareReplaySource(b.Source, r.Open.PublicationPlan); err != nil {
		return nil, err
	}
	defer func() { n.replaySource = nil }()
	expected, err := n.verifyAuctionWitness(ctx, r, b.Witness, nil, nil)
	if err != nil {
		return nil, err
	}
	var input protocol.Input
	if err = protocol.UnmarshalSSZ(&input, r.OriginalInput); err != nil {
		return nil, err
	}
	parent := n.CurrentHeader()
	frozen := n.frozenExecution()
	frozen.KeyRevealWitnesses = r.KeyRevealWitnesses
	h, err := execution.NormalHeader(n.config, parent, protocol.ConsensusHeight(n.head.H), n.head.BlockID, r.Open.ExecutionTime, input.Random, input.Coinbase)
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
	_, profile := n.image.ProfilesAt(r.Header.Height)
	interval, err := export(normalInterval{db: db, parent: parent, header: h, frozen: frozen, profile: profile, executionRoot: expected.ExecutionRoot, winner: r.Winner.Bid.SequencerIndex, input: &input})
	if err != nil {
		return nil, err
	}
	if err := n.importRecord(ctx, b.Record, r, matchReplayHead(expected)); err != nil {
		return nil, err
	}
	return interval, nil
}
