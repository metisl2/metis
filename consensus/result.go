package consensus

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func (round Round) Verify(ctx context.Context, r *protocol.Record, domain protocol.BlockIDDomain) (VerifiedResult, error) {
	if r.Header.Kind == 0 {
		return VerifiedResult{}, errors.New("unsigned draft result kind")
	}
	if err := protocol.VerifySignature(round.SignaturePolicy(), protocol.ResultSigning, &r.Header, r.Signature, round.Native.ValidatorKey); err != nil {
		return VerifiedResult{}, err
	}
	native, c, body, err := round.Evaluate(ctx, r)
	if err != nil {
		return VerifiedResult{}, err
	}
	if !SameBody(body, r.Body) {
		return VerifiedResult{}, errors.New("result body differs from replay")
	}
	h, err := round.Finalize(r, native, c, body, r.Header.Time)
	if err != nil {
		return VerifiedResult{}, err
	}
	if h != r.Header {
		return VerifiedResult{}, errors.New("result header differs from replay")
	}

	headerRoot, err := protocol.HashTreeRoot(&h)
	if err != nil {
		return VerifiedResult{}, err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(headerRoot), domain)
	e, root := round.Head.E, round.Head.ExecutionRoot
	if protocol.CommitResult(h.Kind) == protocol.Normal {
		e, root = c.Block.NumberU64(), c.Block.Root()
	}
	return VerifiedResult{protocol.Head{H: h.Height, E: e, Time: h.Time, BlockID: common.Hash(id), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: root}, native, c}, nil
}

func SameBody(a, b protocol.ResultBody) bool {
	x, err := protocol.HashTreeRoot(&a)
	if err != nil {
		return false
	}
	y, err := protocol.HashTreeRoot(&b)
	return err == nil && x == y
}

type VerifiedResult struct {
	Head      protocol.Head
	Native    state.BidState
	Candidate *execution.Candidate
}

// Begin the native transition and connect its request consumer to the same EL candidate.
func (n Round) BeginNormal(frozen *execution.NormalContext, h *types.Header, height, index, bid uint64) (*state.BidState, error) {
	request, err := n.keyRequestContext(frozen.KeyReveals)
	if err != nil {
		return nil, err
	}
	return n.beginNormal(frozen, h, height, index, bid, request)
}

func (n Round) keyRequestContext(reveals []protocol.KeyReveal) (state.RequestContext, error) {
	request := state.RequestContext{SignaturePolicy: n.SignaturePolicy(), Instance: n.Image.ConsensusProfile().Instance, Hub: n.Frozen.Hub, Parent: n.Native}
	err := request.AuthenticateKeyReveals(reveals)
	return request, err
}

func (n Round) beginNormal(frozen *execution.NormalContext, h *types.Header, height, index, bid uint64, request state.RequestContext) (*state.BidState, error) {
	request.Height, request.ExecutionHeight, request.Time = height, h.Number.Uint64(), h.Time
	native, withdrawals, err := n.Native.BeginNormal(index, bid, h.Number.Uint64())
	if err != nil {
		return nil, err
	}
	frozen.Withdrawals = withdrawals
	frozen.Consume = func(requests []protocol.HubRequest) ([]protocol.DepositResolution, error) {
		return native.EndNormal(request, index, bid, requests)
	}
	return &native, nil
}

// PreExecuteNormal builds an isolated successor against this round's authenticated parent.
func (n Round) PreExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Input) (*CandidateTransition, error) {
	request, err := n.keyRequestContext(input.KeyReveals)
	if err != nil {
		return nil, err
	}
	return n.preExecuteNormal(ctx, o, index, input, request)
}

func (n Round) preExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Input, request state.RequestContext) (*CandidateTransition, error) {
	if err := n.ValidateOpen(*o); err != nil {
		return nil, err
	}
	if n.Native.Members[index].JailUntil > o.OpenTime {
		return nil, errors.New("sequencer jailed at open")
	}
	parent := n.Chain.CurrentHeader()
	if parent == nil {
		return nil, errors.New("missing common execution parent")
	}
	h, err := execution.NormalHeader(n.Chain.Config(), parent, protocol.ConsensusHeight(n.Head.H), n.Head.BlockID, o.ExecutionTime, input.Random, input.Coinbase)
	if err != nil {
		return nil, err
	}
	frozen := n.FrozenExecution()
	frozen.KeyReveals = input.KeyReveals
	native, err := n.beginNormal(&frozen, h, o.Height, index, input.BidGwei, request)
	if err != nil {
		return nil, err
	}
	db, err := n.OpenCandidateState(parent.Root)
	if err != nil {
		return nil, err
	}
	txs := make(types.Transactions, len(input.Transactions))
	for i, raw := range input.Transactions {
		tx := new(types.Transaction)
		if err := tx.UnmarshalBinary(raw); err != nil {
			return nil, err
		}
		txs[i] = tx
	}
	c, err := execution.ExecuteNormal(ctx, n.Chain, parent, db, h, txs, frozen, n.CollectWitness)
	if err != nil {
		return nil, err
	}
	if err = native.CommitOutbox(c.Outbox); err != nil {
		return nil, err
	}
	if o.PublicationPlan != n.ParentPublication {
		if err = n.Image.PublishAnchor(native, o.PublicationPlan); err != nil {
			return nil, err
		}
	}
	return &CandidateTransition{Native: *native, Execution: c}, nil
}
