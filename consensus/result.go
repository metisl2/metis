package consensus

import (
	"context"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/stateless"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

func (round Round) Verify(ctx context.Context, r *protocol.Record) (SignedResult, error) {
	return round.verifySigned(ctx, r, nil)
}

// VerifyStored checks a signed historical representation against the native
// replay already opened from the same row. State and roles are reverified.
func (round Round) VerifyStored(ctx context.Context, r *protocol.Record, f protocol.NativeReplay) (SignedResult, error) {
	if !f.Matches(r) {
		return SignedResult{}, errors.New("signed record differs from stored replay")
	}
	return round.verifySigned(ctx, r, &f)
}

func (round Round) verifySigned(ctx context.Context, r *protocol.Record, stored *protocol.NativeReplay) (SignedResult, error) {
	if err := round.authenticateRecord(r); err != nil {
		return SignedResult{}, err
	}
	return round.applySigned(ctx, r, protocol.CandidateBytes{}, stored)
}

// VerifyMaterial authenticates one representation against this parent. The
// returned material can be used by another independent verification without
// reopening the delivery. Authorization does not travel with it.
func (round Round) VerifyMaterial(ctx context.Context, m protocol.SignedRecord) (Successor, protocol.SignedRecord, error) {
	r := m.Fields()
	if err := round.authenticateRecord(&r); err != nil {
		return Successor{}, protocol.SignedRecord{}, err
	}
	var stored *protocol.NativeReplay
	if f := m.Native(); f.Public().Kind() != 0 {
		stored = &f
	}
	result, err := round.applySigned(ctx, &r, m.CandidateBytes(), stored)
	if err != nil {
		return Successor{}, protocol.SignedRecord{}, err
	}
	if stored == nil {
		m, err = m.WithReplay(result.Replay)
	}
	return result.Successor, m, err
}

func (round *Round) authenticateRecord(r *protocol.Record) error {
	if r.Header.Kind == 0 {
		return errors.New("unsigned draft result kind")
	}
	parentKey := round.Native.ValidatorKey
	var bidderKey protocol.KeyRecord
	if r.Validator == nil {
		bidderKey = round.Native.Members[r.Winner.Bid.SequencerIndex].Key
	}
	if err := r.ValidateSignerKeys(protocol.NetworkInstanceID(round.Image.NetworkInstanceID()), bidderKey, parentKey); err != nil {
		return err
	}
	// A complete signed carrier supplies its own role openings. Live auction
	// and header verification still use the local store.
	round.PublicKey = func(ref protocol.KeyRecord) ([]byte, error) {
		switch ref {
		case parentKey:
			return r.SignerKeys[len(r.SignerKeys)-1].PublicKey, nil
		case bidderKey:
			return r.SignerKeys[0].PublicKey, nil
		default:
			return nil, protocol.ErrPublicKeyUnavailable
		}
	}
	if err := verifyRoundSignature(*round, r.BuildContext().ExecutionTime, protocol.ResultSigning, &r.Header, r.Signature, round.Native.ValidatorKey); err != nil {
		return err
	}
	return nil
}

func (round Round) applySigned(ctx context.Context, r *protocol.Record, pending protocol.CandidateBytes, stored *protocol.NativeReplay) (SignedResult, error) {
	var input liveInput
	if stored != nil {
		input.candidate = stored.Candidate()
	} else {
		input.pending = pending
	}
	native, c, body, err := round.evaluate(ctx, r, &input)
	if err != nil {
		return SignedResult{}, err
	}
	if !body.Equal(r.Decision) {
		return SignedResult{}, errors.New("result body differs from replay")
	}
	h, err := round.Finalize(r, native, c, body, r.Header.Time)
	if err != nil {
		return SignedResult{}, err
	}
	if h != r.Header {
		return SignedResult{}, errors.New("result header differs from replay")
	}

	if stored == nil {
		replay, err := input.candidate.Replay(r)
		if err != nil {
			return SignedResult{}, err
		}
		stored = &replay
	}
	if _, err := stored.Public().CheckKeyRevealWitnessCount(len(r.KeyRevealWitnesses)); err != nil {
		return SignedResult{}, err
	}

	successor, err := round.replayResult(h, native, c)
	return SignedResult{successor, *stored}, err
}

// ReplayConditional applies the deterministic relation. A successor by itself
// supplies no authorization. Publication needs independent range evidence.
func (round Round) ReplayConditional(ctx context.Context, f *protocol.NativeReplay) (Successor, error) {
	if f == nil || f.Public().Kind() == 0 {
		return Successor{}, errors.New("unsigned draft result kind")
	}
	if err := ctx.Err(); err != nil {
		return Successor{}, err
	}
	if f.Public().Body().IsValidator() {
		return round.replayValidator(ctx, f)
	}
	return round.replayAuction(ctx, f.Public(), f)
}

// ReplayProvenPenalty checks all public constraints on an already authenticated
// penalty. Its caller must separately establish the Accepted State relation.
func (round Round) ReplayProvenPenalty(ctx context.Context, r *protocol.PublicReplay) (Successor, error) {
	if err := r.CheckInvalidProjection(round.Native.Execution.MaxTransactions); err != nil {
		return Successor{}, err
	}
	return round.replayAuction(ctx, *r, nil)
}

func (round Round) replayAuction(ctx context.Context, r protocol.PublicReplay, full *protocol.NativeReplay) (Successor, error) {
	if err := ctx.Err(); err != nil {
		return Successor{}, err
	}
	production, ok := r.Body().Auction()
	if !ok {
		return Successor{}, errors.New("missing production")
	}
	if _, err := round.ValidateOpen(production.Open); err != nil {
		return Successor{}, err
	}
	auction, err := production.Open.AuctionID()
	if err != nil {
		return Successor{}, err
	}
	if err := round.validateBid(&production.Open, auction, production.Winner.Bid, production.Winner.Descriptor); err != nil {
		return Successor{}, err
	}
	selected, err := production.Open.SelectBid(&production.Winner.Bid, production.Selection.SignedTime)
	if err != nil || selected != production.Selection {
		return Successor{}, errors.Join(err, errors.New("selection differs from winner or deadline"))
	}
	fault, err := production.Decision.KeyRevealFault()
	if err != nil {
		return Successor{}, err
	}
	start := production.Decision.DecisionWindowStart
	end, err := protocol.DecisionDeadline(production.Open, selected, start)
	if err != nil {
		return Successor{}, err
	}

	var native state.BidState
	var candidate *execution.Candidate
	if r.Header().Time < start {
		err := errors.New("result before authorized window")
		if full != nil {
			return Successor{}, invalidDecision{err}
		}
		return Successor{}, err
	}
	if full == nil {
		native, err = round.Native.ApplyDiscipline(production.Winner.Bid.SequencerIndex, production.Winner.Bid.Amount, r.Header().Time, protocol.InvalidPayload)
		if err != nil {
			return Successor{}, err
		}
	} else {
		var predicate uint8
		var computedFault *protocol.KeyRevealFaultLocator
		native, candidate, predicate, computedFault, err = round.evaluateAuction(ctx, production, r.Header(), full.Candidate(), (*state.RequestContext).ReplayKeyReveals, end)
		if err != nil {
			return Successor{}, err
		}
		if (fault == nil) != (computedFault == nil) || fault != nil && *fault != *computedFault {
			return Successor{}, protocol.ErrKeyRevealFaultLocator
		}
		if predicate != production.Decision.Predicate {
			return Successor{}, errors.New("result predicate differs from replay")
		}
	}
	root, err := r.Body().BodyRoot()
	if err != nil {
		return Successor{}, err
	}
	header, err := round.finalizeReplay(production.Open.Context(), selected.SignedTime, r.Header().Kind, native, candidate, root, r.Header().Time)
	if err != nil || header != r.Header() {
		return Successor{}, errors.Join(err, errors.New("result header differs from replay"))
	}
	return round.replayResult(header, native, candidate)
}

func (round Round) replayValidator(ctx context.Context, r *protocol.NativeReplay) (Successor, error) {
	native, c, err := round.evaluateValidator(ctx, r.Public().Body().BuildContext(), r.Candidate(), (*state.RequestContext).ReplayKeyReveals)
	if err != nil {
		return Successor{}, err
	}
	root, err := r.Public().Body().BodyRoot()
	if err != nil {
		return Successor{}, err
	}
	header, err := round.finalizeReplay(r.Public().Body().BuildContext(), 0, r.Public().Header().Kind, native, c, root, r.Public().Header().Time)
	if err != nil || header != r.Public().Header() {
		return Successor{}, errors.Join(err, errors.New("validator result header differs from replay"))
	}
	return round.replayResult(header, native, c)
}

func (round Round) replayResult(h protocol.ResultHeader, native state.BidState, c *execution.Candidate) (Successor, error) {
	headerRoot, err := protocol.HashTreeRoot(&h)
	if err != nil {
		return Successor{}, err
	}
	id := protocol.DeriveBlockID(protocol.HeaderRoot(headerRoot))
	e, root := round.Head.E, round.Head.ExecutionRoot
	var effect ExecutionEffect
	switch protocol.CommitResult(h.Kind) {
	case protocol.Normal:
		e, root = c.Block.NumberU64(), c.Block.Root()
		effect.block = c
	case protocol.InvalidPayload:
		// Only predicates that ran the complete candidate have an opening.
		if c != nil && c.Block == nil {
			effect.prefix = c.Witness
		} else {
			effect.opening = c
		}
	}
	head := protocol.Head{H: h.Height, E: e, Time: h.Time, BlockID: common.Hash(id), ConsensusRoot: h.ConsensusRoot, ExecutionHash: h.ExecutionHash, ExecutionRoot: root}
	return Successor{head, native, effect}, nil
}

// SignedResult is produced only after checking the historical role signatures.
type SignedResult struct {
	Successor
	Replay protocol.NativeReplay
}

type Successor struct {
	Head      protocol.Head
	Native    state.BidState
	Execution ExecutionEffect
}

// ExecutionEffect distinguishes an installable NORMAL, an isolated penalty
// opening, and a result that needed no EL execution.
type ExecutionEffect struct {
	block, opening *execution.Candidate
	prefix         *stateless.Witness
}

func (e ExecutionEffect) Witness() *stateless.Witness {
	if c := e.Executed(); c != nil {
		return c.Witness
	}
	return e.prefix
}

func (e ExecutionEffect) Block() *execution.Candidate   { return e.block }
func (e ExecutionEffect) Opening() *execution.Candidate { return e.opening }
func (e ExecutionEffect) Executed() *execution.Candidate {
	if e.block != nil {
		return e.block
	}
	return e.opening
}

// BidTerms freezes the producer before transactions run. Only the pool
// builder can supply a receipt-dependent price. Historical consumers
// always use a committed amount, including zero.
type BidTerms struct {
	index, gwei uint64
	prices      *PoolBidPrices
}

func FixedBid(index, gwei uint64) *BidTerms { return &BidTerms{index: index, gwei: gwei} }

// Begin the native transition and connect its request consumer to the same EL candidate.
func (n Round) BeginNormal(ctx context.Context, frozen *execution.NormalContext, h *types.Header, height uint64, bid *BidTerms) (*state.BidState, error) {
	request, err := n.keyRequestContext(h.Time, frozen.KeyReveals, frozen.KeyRevealWitnesses)
	if err != nil {
		return nil, err
	}
	return n.beginNormal(ctx, frozen, h, height, bid, request)
}

func (n Round) newRequestContext(executionTime uint64) state.RequestContext {
	return state.RequestContext{SignaturePolicy: n.Image.Schedule.RulesAt(executionTime).Enrollment, Instance: n.Image.NetworkInstanceID(), Hub: n.Frozen.Hub, Parent: n.Native, Height: n.Head.H + 1}
}

func (n Round) keyRequestContext(executionTime uint64, reveals []protocol.KeyRevealCommitment, witnesses []protocol.KeyRevealSidecar) (state.RequestContext, error) {
	request := n.newRequestContext(executionTime)
	err := request.AuthenticateKeyRevealCommitments(reveals, witnesses)
	return request, err
}

func (n Round) beginNormal(ctx context.Context, frozen *execution.NormalContext, h *types.Header, height uint64, bid *BidTerms, request state.RequestContext) (*state.BidState, error) {
	beneficiary := n.Native.Validator
	if bid != nil {
		beneficiary = n.Native.Members[bid.index].Beneficiary
	}
	if beneficiary == (state.Address{}) || h.Coinbase != common.Address(beneficiary) || h.MixDigest != (common.Hash{}) {
		return nil, errors.New("NORMAL header differs from parent beneficiary or zero mix digest")
	}
	request.Height, request.ExecutionHeight, request.Time = height, h.Number.Uint64(), h.Time
	if bid != nil && bid.prices == nil {
		if err := n.Native.ValidateBid(bid.index, bid.gwei); err != nil {
			return nil, err
		}
	}
	native, withdrawals, err := n.Native.BeginNormal(h.Number.Uint64())
	if err != nil {
		return nil, err
	}
	frozen.Withdrawals = withdrawals
	frozen.PriceBid = nil
	if bid != nil {
		terms := *bid
		frozen.PriceBid = func(txs types.Transactions, receipts types.Receipts) (state.BidPayment, error) {
			if terms.prices == nil {
				return state.WinningBid(terms.index, terms.gwei), nil
			}
			amount, err := terms.prices.quote(ctx, n.Native, terms.index, h.BaseFee, txs, receipts)
			if err != nil {
				return state.BidPayment{}, err
			}
			return state.WinningBid(terms.index, amount), n.Native.ValidateBid(terms.index, amount)
		}
	}
	frozen.Consume = func(settled state.BidPayment, requests []protocol.HubRequest) (state.EndBlockResolution, error) {
		return native.EndNormal(request, settled, requests)
	}
	return &native, nil
}

// PreExecuteNormal builds an isolated successor against this round's authenticated parent.
func (n Round) PreExecuteNormal(ctx context.Context, o *protocol.Open, index uint64, input *protocol.Quote, witnesses ...protocol.KeyRevealSidecar) (*CandidateTransition, error) {
	request, err := n.keyRequestContext(o.ExecutionTime, input.KeyReveals, witnesses)
	if err != nil {
		return nil, err
	}
	if err := n.checkBidContext(o); err != nil {
		return nil, err
	}
	draft := newDraft(input.Transactions, input.KeyReveals, types.LatestSigner(n.Chain.Config()))
	return n.preExecuteDraft(ctx, o.Context(), FixedBid(index, input.BidGwei), draft, request)
}

// Check the auction-only fields before the common path authenticates the
// execution parent for either producer.
func (n Round) checkBidContext(o *protocol.Open) error {
	if err := n.Image.Schedule.CheckOpen(o); err != nil {
		return err
	}
	if expected, err := o.Context().AuctionOpen(o.Attempt); err != nil || expected != *o {
		return errors.Join(errOpenMismatch, err)
	}
	return nil
}

func (n Round) preExecuteDraft(ctx context.Context, o protocol.BuildContext, bid *BidTerms, draft *candidateDraft, request state.RequestContext) (*CandidateTransition, error) {
	input := draft.input()
	size, err := protocol.SizeSSZ(&input)
	if err != nil {
		return nil, err
	}
	return n.preExecuteNormal(ctx, o, bid, normalInput{draft, size, draft.reveals}, request)
}

func (n Round) preExecuteNormal(ctx context.Context, o protocol.BuildContext, bid *BidTerms, input normalInput, request state.RequestContext) (*CandidateTransition, error) {
	count, err := input.transactions.TransactionCount()
	if err != nil {
		return nil, err
	}
	if uint64(input.size) > n.Native.Execution.MaxCandidateBytes || uint64(count) > n.Native.Execution.MaxTransactions { // #nosec G115 -- nonnegative size and count from the candidate or draft.
		return nil, errors.New("candidate exceeds parent execution limits")
	}
	parent, h, err := n.ProductionHeaders(o, bid)
	if err != nil {
		return nil, err
	}
	frozen := n.FrozenExecution()
	frozen.KeyReveals, frozen.KeyRevealWitnesses = input.reveals, request.KeyRevealWitnesses()
	native, err := n.beginNormal(ctx, &frozen, h, o.Height, bid, request)
	if err != nil {
		return nil, err
	}
	c, executionErr := execution.ExecuteInput(ctx, n.Chain, parent, n.Candidates, h, input.transactions, frozen)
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
