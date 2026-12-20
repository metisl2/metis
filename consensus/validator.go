package consensus

import (
	"context"
	"errors"
	"log/slog"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/internal/telemetry"
	"github.com/metisl2/metis/protocol"
	rolesigner "github.com/metisl2/metis/signer"
	"github.com/metisl2/metis/state"
)

var ErrEligibleSequencer = errors.New("validator build requires an empty eligible set")

// ProductionHeaders authenticates both parent anchors and the signed execution
// time. Only an auction has a bidder. Index zero is an ordinary winning index.
func (n Round) ProductionHeaders(c protocol.BuildContext, bid *protocol.Bid) (*types.Header, *types.Header, error) {
	parent := n.Chain.CurrentHeader()
	expected, err := NewBuildContext(n.Head, n.Native.ValidatorKey, n.Image, parent, c.PublicationPlan, c.OpenTime, n.Native.Execution.MaxCandidateBytes)
	if err != nil {
		return nil, nil, err
	}
	if expected != c || common.Hash(n.Native.Tree.Root()) != n.Head.ConsensusRoot {
		return nil, nil, errOpenMismatch
	}
	if err = n.Native.Execution.Validate(parent.GasLimit); err != nil {
		return nil, nil, err
	}
	if _, err = n.validatePlan(c, parent); err != nil {
		return nil, nil, err
	}
	beneficiary := n.Native.Validator
	if bid != nil {
		beneficiary, err = n.Native.SequencerBeneficiary(bid.SequencerIndex, c.OpenTime)
		if err != nil {
			return nil, nil, err
		}
	} else {
		if err := n.Image.Schedule.CheckProduction(c, 0); err != nil {
			return nil, nil, err
		}
		eligible, err := n.Native.Eligible(c.OpenTime)
		if err != nil {
			return nil, nil, err
		}
		if len(eligible) != 0 {
			return nil, nil, ErrEligibleSequencer
		}
	}
	h, err := execution.NormalHeader(n.Chain.Config(), parent, protocol.ConsensusHeight(n.Head.H), n.Head.BlockID, c.ExecutionTime, common.Address(beneficiary), n.Native.Execution)
	return parent, h, err
}

func (n Round) evaluateValidator(ctx context.Context, r *protocol.ReplayRecord, witnesses []protocol.KeyRevealSidecar, finalized bool) (state.BidState, *execution.Candidate, error) {
	var zero state.BidState
	if _, err := r.CheckPayload(); err != nil {
		return zero, nil, invalidDecision{err}
	}
	input, predicate, err := n.decodeCandidate(r.OriginalInput)
	if err != nil || predicate != 0 {
		return zero, nil, invalidDecision{errors.Join(err, errors.New("invalid validator candidate"))}
	}
	c := r.BuildContext()
	request := n.newRequestContext(c.ExecutionTime)
	if finalized {
		err = request.ApplyFinalizedKeyReveals(input.KeyReveals, nil)
	} else {
		err = request.AuthenticateKeyRevealCommitments(input.KeyReveals, witnesses)
	}
	if err != nil {
		return zero, nil, err
	}
	transition, err := n.preExecuteNormal(ctx, c, nil, &input, request, nil)
	if err != nil {
		return zero, nil, err
	}
	return transition.Native, transition.Execution, nil
}

// Bound repeated EVM executions of a local draft. The last execution retains
// every system operation and admitted reveal even if all ordinary txs go.
const maxDraftRetries = 4

func (n *Auction) produceValidator(ctx context.Context, clock Clock, s *rolesigner.Signer, c protocol.BuildContext) ([]byte, error) {
	_, header, err := n.ProductionHeaders(c, nil)
	if err != nil {
		return nil, err
	}
	reveals, witnesses, reserved, err := fitKeyReveals(n.LocalReveals(c.ProtocolVersion), c.MaxCandidateBytes)
	if err != nil {
		return nil, err
	}
	request, err := n.keyRequestContext(c.ExecutionTime, reveals, witnesses)
	if err != nil {
		return nil, err
	}
	input := protocol.CandidateInput{KeyReveals: reveals}
	if n.Pool != nil {
		input.Transactions, err = n.Pool.Select(c.Parent, header, c.MaxCandidateBytes-reserved)
		if err != nil {
			return nil, err
		}
	}
	var transition *CandidateTransition
	for retry := 0; ; retry++ {
		transition, err = n.preExecuteNormal(ctx, c, nil, &input, request, nil)
		if err == nil {
			break
		}
		if len(input.Transactions) == 0 {
			return nil, err
		}
		input.Transactions, err = n.trimDraft(input.Transactions, err)
		if err != nil {
			return nil, err
		}
		if retry >= maxDraftRetries {
			input.Transactions = nil
		}
	}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		return nil, err
	}
	payload, err := c.ValidatorPayload(raw)
	if err != nil {
		return nil, err
	}
	if err = clock.WaitUntil(ctx, max(c.ExecutionTime, c.Parent.Time+c.Pacing)); err != nil {
		return nil, err
	}
	r := protocol.Record{Validator: &protocol.ValidatorBuild{Context: c, Payload: payload}, OriginalInput: raw, SignerKeys: []protocol.SigningKey{s.Key()}, KeyRevealWitnesses: witnesses}
	r.Header.Kind = uint8(protocol.Normal)
	r.Header, err = n.Finalize(&r, transition.Native, transition.Execution, r.Decision, clock.Now())
	if err != nil {
		return nil, err
	}
	if n.PinValidator != nil {
		if err = n.PinValidator(c); err != nil {
			return nil, err
		}
	}
	r.Signature, err = s.SignResult(ctx, &r, 0)
	if err != nil {
		return nil, err
	}
	telemetry.Log(ctx, slog.LevelInfo, "validator signed NORMAL", "height", c.Height, "open_time", c.OpenTime, "transactions", len(input.Transactions), "reveals", len(reveals))
	return protocol.MarshalSSZ(&r)
}
