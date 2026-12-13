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
	parentKey := round.Native.ValidatorKey
	bidderKey := round.Native.Members[r.Winner.Bid.SequencerIndex].Key
	if err := r.ValidateSignerKeys(protocol.NetworkInstanceID(round.Image.ConsensusProfile().Instance), bidderKey, parentKey); err != nil {
		return VerifiedResult{}, err
	}
	// A complete signed carrier supplies its own role openings. Live auction
	// and header verification still use the local store.
	round.PublicKey = func(ref protocol.KeyRecord) ([]byte, error) {
		switch ref {
		case parentKey:
			return r.SignerKeys[1].PublicKey, nil
		case bidderKey:
			return r.SignerKeys[0].PublicKey, nil
		default:
			return nil, protocol.ErrPublicKeyUnavailable
		}
	}
	if err := verifyRoundSignature(round, protocol.ResultSigning, &r.Header, r.Signature, round.Native.ValidatorKey); err != nil {
		return VerifiedResult{}, err
	}
	native, c, body, err := round.Evaluate(ctx, r)
	if err != nil {
		return VerifiedResult{}, err
	}
	if !SameBody(body, r.Body) {
		return VerifiedResult{}, errors.New("result body differs from replay")
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return VerifiedResult{}, err
	}
	pops, err := inputs.KeyRevealAuthStatements()
	if err != nil {
		return VerifiedResult{}, err
	}
	if len(pops) != len(r.KeyRevealWitnesses) {
		return VerifiedResult{}, errors.New("signed record contains an incorrect key reveal witness count")
	}
	h, err := round.Finalize(r, native, c, body, r.Header.Time)
	if err != nil {
		return VerifiedResult{}, err
	}
	if h != r.Header {
		return VerifiedResult{}, errors.New("result header differs from replay")
	}

	return round.replayResult(h, native, c, domain)
}

// ReplayAccepted applies the deterministic relation. The caller must obtain
// signature authentication from the specific verified Accepted publication.
func (round Round) ReplayAccepted(ctx context.Context, r *protocol.ReplayRecord, domain protocol.BlockIDDomain) (VerifiedResult, error) {
	if r.Header.Kind == 0 {
		return VerifiedResult{}, errors.New("unsigned draft result kind")
	}
	if _, err := round.ValidateOpen(r.Open); err != nil {
		return VerifiedResult{}, err
	}
	auction, err := r.Open.AuctionID()
	if err != nil {
		return VerifiedResult{}, err
	}
	if err := round.validateBid(&r.Open, auction, r.Winner.Bid, r.Winner.Descriptor); err != nil {
		return VerifiedResult{}, err
	}
	selected, err := selection(&r.Open, &r.Winner.Bid, r.Selection.SignedTime)
	if err != nil || selected != r.Selection {
		return VerifiedResult{}, errors.Join(err, errors.New("selection differs from winner or deadline"))
	}
	fault, err := r.Body.KeyRevealFault()
	if err != nil {
		return VerifiedResult{}, err
	}
	start := r.Body.DecisionWindowStart
	end, err := protocol.DecisionDeadline(r.Open, selected, start)
	if err != nil {
		return VerifiedResult{}, err
	}

	native, candidate, predicate, computedFault, err := round.evaluateReplay(ctx, r, nil, start, end, true)
	if err != nil {
		return VerifiedResult{}, err
	}
	if (fault == nil) != (computedFault == nil) || fault != nil && *fault != *computedFault {
		return VerifiedResult{}, protocol.ErrKeyRevealFaultLocator
	}
	body := r.Body
	body.OpenRoot, err = protocol.HashTreeRoot(&r.Open)
	if err != nil {
		return VerifiedResult{}, err
	}
	body.SelectionRoot, err = selected.SelectionID()
	if err != nil {
		return VerifiedResult{}, err
	}
	body.Payload, body.ExecutionHash = common.Hash(r.Winner.Bid.Payload), round.Head.ExecutionHash
	body.Predicate = predicate
	if r.Header.Kind == uint8(protocol.Normal) {
		body.ExecutionHash = candidate.Block.Hash()
	}
	if r.Body.OpenRoot != body.OpenRoot || r.Body.SelectionRoot != body.SelectionRoot || r.Body.Payload != body.Payload || r.Body.ExecutionHash != body.ExecutionHash || r.Body.Predicate != body.Predicate {
		return VerifiedResult{}, errors.New("result body differs from replay")
	}
	root, err := protocol.HashTreeRoot(&body)
	if err != nil {
		return VerifiedResult{}, err
	}
	header, err := round.finalizeReplay(&r.Open, &selected, r.Header.Kind, native, candidate, root, r.Header.Time)
	if err != nil || header != r.Header {
		return VerifiedResult{}, errors.Join(err, errors.New("result header differs from replay"))
	}
	return round.replayResult(header, native, candidate, domain)
}

func (round Round) replayResult(h protocol.ResultHeader, native state.BidState, c *execution.Candidate, domain protocol.BlockIDDomain) (VerifiedResult, error) {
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
	request, err := n.keyRequestContext(frozen.KeyReveals, frozen.KeyRevealWitnesses)
	if err != nil {
		return nil, err
	}
	return n.beginNormal(frozen, h, height, index, &bid, request)
}

func (n Round) newRequestContext() state.RequestContext {
	return state.RequestContext{SignaturePolicy: n.SignaturePolicy(), Instance: n.Image.ConsensusProfile().Instance, Hub: n.Frozen.Hub, Parent: n.Native, Height: n.Head.H + 1}
}

func (n Round) keyRequestContext(reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar) (state.RequestContext, error) {
	request := n.newRequestContext()
	err := request.AuthenticateKeyRevealCommitments(reveals, witnesses)
	return request, err
}

func (n Round) beginNormal(frozen *execution.NormalContext, h *types.Header, height, index uint64, bid *uint64, request state.RequestContext) (*state.BidState, error) {
	member, ok := n.Native.Members[index]
	if !ok || member.Beneficiary == (state.Address{}) || h.Coinbase != common.Address(member.Beneficiary) || h.MixDigest != (common.Hash{}) {
		return nil, errors.New("NORMAL header differs from parent sequencer beneficiary or zero mix digest")
	}
	request.Height, request.ExecutionHeight, request.Time = height, h.Number.Uint64(), h.Time
	native, withdrawals, err := n.Native.BeginNormal(index, *bid, h.Number.Uint64())
	if err != nil {
		return nil, err
	}
	frozen.Withdrawals = withdrawals
	frozen.Consume = func(requests []protocol.HubRequest) (state.EndBlockResolution, error) {
		return native.EndNormal(request, index, *bid, requests)
	}
	return &native, nil
}

// PreExecuteNormal builds an isolated successor against this round's authenticated parent.
func (n Round) PreExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Input, witnesses ...protocol.KeyRevealSidecar) (*CandidateTransition, error) {
	request, err := n.keyRequestContext(input.KeyReveals, witnesses)
	if err != nil {
		return nil, err
	}
	return n.preExecuteNormal(ctx, o, index, input, request, nil)
}

func (n Round) preExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Input, request state.RequestContext, prices *PoolBidPrices) (*CandidateTransition, error) {
	size, err := protocol.SizeSSZ(input)
	if err != nil {
		return nil, err
	}
	if uint64(size) > n.Native.Execution.MaxCandidateBytes || uint64(len(input.Transactions)) > n.Native.Execution.MaxTransactions { // #nosec G115 -- SizeSSZ returned a nonnegative byte count.
		return nil, errors.New("candidate exceeds parent execution limits")
	}
	parent, h, err := n.CandidateHeaders(*o, index)
	if err != nil {
		return nil, err
	}
	frozen := n.FrozenExecution()
	frozen.KeyReveals, frozen.KeyRevealWitnesses = input.KeyReveals, request.KeyRevealWitnesses()
	native, err := n.beginNormal(&frozen, h, o.Height, index, &input.BidGwei, request)
	if err != nil {
		return nil, err
	}
	if prices != nil {
		frozen.AfterTransactions = func(txs types.Transactions, receipts types.Receipts) error {
			amount, err := prices.quote(ctx, n.Native, index, h.BaseFee, txs, receipts)
			if err != nil {
				return err
			}
			if err := n.Native.ValidateBid(index, amount); err != nil {
				return err
			}
			input.BidGwei = amount
			return nil
		}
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
	c, executionErr := execution.ExecuteNormal(ctx, n.Chain, parent, db, h, txs, frozen, n.CollectWitness)
	if executionErr != nil {
		if _, oversized := errors.AsType[*execution.BlockSizeError](executionErr); !oversized || c == nil {
			return nil, executionErr
		}
		// Predicate 5 replays the entire isolated NORMAL, including its native write paths.
	}
	if err = native.CommitOutbox(c.Outbox); err != nil {
		return nil, err
	}
	if o.PublicationPlan != n.ParentPublication {
		if err = n.Image.PublishAnchor(native, o.PublicationPlan); err != nil {
			return nil, err
		}
	}
	return &CandidateTransition{Native: *native, Execution: c}, executionErr
}

// CandidateHeaders returns the checked execution parent and its proposed successor.
func (n Round) CandidateHeaders(o protocol.Open, index uint64) (parent, candidate *types.Header, err error) {
	parent, err = n.ValidateOpen(o)
	if err != nil {
		return nil, nil, err
	}
	beneficiary, err := n.Native.SequencerBeneficiary(index, o.OpenTime)
	if err != nil {
		return nil, nil, err
	}
	candidate, err = execution.NormalHeader(n.Chain.Config(), parent, protocol.ConsensusHeight(n.Head.H), n.Head.BlockID, o.ExecutionTime, common.Address(beneficiary), n.Native.Execution)
	if err != nil {
		return nil, nil, err
	}
	return parent, candidate, nil
}
