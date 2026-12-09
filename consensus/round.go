package consensus

import (
	"bytes"
	"context"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	elstate "github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

const (
	MaxCandidateBytes = protocol.MaxCandidateBytes

	BidWindowSeconds       = 2
	SelectionWindowSeconds = 1
	revealWindowSeconds    = 2
)
const (
	InvalidCandidateSSZ  = protocol.InvalidCandidateSSZPredicate
	InvalidExecutionHash = protocol.InvalidExecutionHashPredicate
	InvalidKeyReveal     = protocol.InvalidKeyRevealPredicate
)
const noticeLeadSeconds uint64 = 1
const interruptedDelivery uint16 = 1

// Round evaluates one auction against its authenticated parent.
type Round struct {
	Head               protocol.Head
	Native             *state.BidState
	Image              *genesis.Image
	Chain              core.ChainContext
	Planned            func(common.Hash) (l1source.Anchor, error)
	ParentPublication  common.Hash
	OpenCandidateState func(common.Hash) (*elstate.StateDB, error)
	PublicKey          func(protocol.KeyRecord) ([]byte, error)
	Frozen             execution.NormalContext
	Published          l1source.Anchor
	AppliedPublication common.Hash
	CollectWitness     bool
}

func (n Round) signingKey(record protocol.KeyRecord) (protocol.SigningKey, error) {
	return record.Resolve(protocol.NetworkInstanceID(n.Image.ConsensusProfile().Instance), n.PublicKey)
}

func verifyRoundSignature[T any](n Round, purpose protocol.SigningPurpose, value *T, sig protocol.NativeSignature, record protocol.KeyRecord) error {
	key, err := n.signingKey(record)
	if err != nil {
		return err
	}
	return protocol.VerifySignature(n.SignaturePolicy(), purpose, value, sig, key)
}

func (n Round) VerifyOpen(o *protocol.SignedOpen) error {
	return verifyRoundSignature(n, protocol.OpenSigning, &o.Open, o.Signature, n.Native.ValidatorKey)
}

func (n Round) SignaturePolicy() protocol.SignaturePolicy {
	profile, _ := n.Image.ProfilesAt(n.Head.H + 1)
	return protocol.SignaturePolicyFor(profile)
}

func (n Round) DAPrice() uint64 {
	return n.Native.DA.Price(n.Published.BaseFee, n.Published.BlobFee)
}

func (n Round) FrozenExecution() execution.NormalContext {
	frozen := n.Frozen
	if n.AppliedPublication != n.ParentPublication {
		frozen.ParentProjection = n.Image.ParentProjection(n.Published)
	}
	frozen.PenaltyGwei = n.Native.Custody.PendingPenaltyGwei
	frozen.Price = uint256.NewInt(n.DAPrice())
	return frozen
}

// CandidateTransition holds isolated successor states before result time and signature.
type CandidateTransition struct {
	Native    state.BidState
	Execution *execution.Candidate
}

func Open(head protocol.Head, validatorKey protocol.KeyRecord, image *genesis.Image, parent *types.Header, publication common.Hash, start, attempt uint64) (protocol.Open, error) {
	if attempt == 0 || head.H == math.MaxUint64 || start < head.Time || start > math.MaxUint64-8 {
		return protocol.Open{}, errors.New("invalid Open height or time")
	}
	if parent == nil || parent.Time == math.MaxUint64 {
		return protocol.Open{}, errors.New("execution parent unavailable")
	}
	executionTime := max(parent.Time+1, start)
	if executionTime > start+1 {
		return protocol.Open{}, errors.New("execution time outside prebuild window")
	}
	proto, exec := image.ProfilesAt(head.H + 1)
	if !protocol.SignaturePolicyFor(proto).Allows(validatorKey.Algorithm) || validatorKey.KeyID == (protocol.Hash{}) {
		return protocol.Open{}, errors.New("invalid validator key commitment")
	}
	contextID, err := protocol.HeightContext(head, proto, exec)
	if err != nil {
		return protocol.Open{}, err
	}
	return protocol.Open{ValidatorKeyID: validatorKey.KeyID, Instance: image.ConsensusProfile().Instance, ProtocolProfile: proto, ExecutionProfile: exec, Parent: head, Height: head.H + 1, Attempt: attempt, OpenTime: start, ExecutionTime: executionTime, BidDeadline: start + BidWindowSeconds, SelectionDeadline: start + BidWindowSeconds + SelectionWindowSeconds, RevealWindow: revealWindowSeconds, Pacing: 1, PublicationPlan: publication, HeightContext: contextID, MaxCandidateBytes: MaxCandidateBytes}, nil
}

func (n Round) ValidateOpenEnvelope(o protocol.Open) error {
	expected, err := Open(n.Head, n.Native.ValidatorKey, n.Image, n.Chain.CurrentHeader(), o.PublicationPlan, o.OpenTime, o.Attempt)
	if err != nil {
		return err
	}
	if expected != o {
		return errors.New("auction Open differs from frozen parent or development profile")
	}
	return nil
}

func (n Round) ValidateOpen(o protocol.Open) error {
	if err := n.ValidateOpenEnvelope(o); err != nil {
		return err
	}
	_, err := n.Planned(o.PublicationPlan)
	return err
}

func (n Round) Admit(r *protocol.Record) error {
	err := n.ValidateOpen(r.Open)
	if err != nil {
		return err
	}

	return n.validateWinner(r)
}

func (n Round) validateWinner(r *protocol.Record) error {
	id, err := r.Open.AuctionID()
	if err != nil {
		return err
	}
	return n.ValidateEntry(&r.Open, id, r.Winner)
}

func (n Round) ValidateEntry(o *protocol.Open, id common.Hash, entry protocol.SignedBid) error {
	b := entry.Bid
	if err := n.validateBid(o, id, b, entry.Descriptor); err != nil {
		return err
	}
	return verifyRoundSignature(n, protocol.BidSigning, &b, entry.Signature, n.Native.Members[b.SequencerIndex].Key)
}

func (n Round) validateBid(o *protocol.Open, id common.Hash, b protocol.Bid, d protocol.ObjectDescriptor) error {
	if d.ObjectType != protocol.CandidateObject || d.CodecVersion != protocol.NativeSSZ || d.OriginalByteLength == 0 || d.OriginalByteLength > o.MaxCandidateBytes {
		return errors.New("invalid candidate descriptor")
	}
	if b.AuctionID != id || b.Payload != protocol.PayloadCommitment(protocol.Hash(id), d, nil) {
		return errors.New("bid commitment mismatch")
	}
	if n.Native.Members[b.SequencerIndex].JailUntil > o.OpenTime {
		return errors.New("sequencer jailed at open")
	}
	if err := n.Native.ValidateBid(b.SequencerIndex, b.Amount); err != nil {
		return err
	}
	member := n.Native.Members[b.SequencerIndex]
	if b.SequencerKeyID != member.Key.KeyID {
		return errors.New("bid KeyID differs from parent binding")
	}

	return nil
}

func (n Round) Selection(r *protocol.Record, now uint64) (protocol.Selection, error) {
	return selection(&r.Open, &r.Winner.Bid, now)
}

func selection(open *protocol.Open, bid *protocol.Bid, now uint64) (protocol.Selection, error) {
	if now < open.BidDeadline || now > open.SelectionDeadline {
		return protocol.Selection{}, errors.New("selection outside deadline")
	}
	winner, err := bid.BidID()
	if err != nil {
		return protocol.Selection{}, err
	}
	return protocol.Selection{AuctionID: bid.AuctionID, WinningBid: winner, SignedTime: now, RevealDeadline: now + open.RevealWindow}, nil
}

func (n Round) VerifySelection(r *protocol.Record) error {
	selected, err := n.Selection(r, r.Selection.SignedTime)
	if err != nil {
		return err
	}
	if selected != r.Selection {
		return errors.New("selection differs from winner or deadline")
	}
	return nil
}

func (n Round) DecisionBody(r *protocol.Record) (protocol.ResultBody, error) {
	err := n.Admit(r)
	if err != nil {
		return protocol.ResultBody{}, err
	}
	if err = n.VerifySelection(r); err != nil {
		return protocol.ResultBody{}, err
	}
	openRoot, err := protocol.HashTreeRoot(&r.Open)
	if err != nil {
		return protocol.ResultBody{}, err
	}
	selectedRoot, err := r.Selection.SelectionID()
	if err != nil {
		return protocol.ResultBody{}, err
	}
	return protocol.ResultBody{OpenRoot: openRoot, SelectionRoot: selectedRoot, Payload: common.Hash(r.Winner.Bid.Payload), ExecutionHash: n.Head.ExecutionHash, DAGasPrice: n.DAPrice(), Recovery: r.Body.Recovery}, nil
}

func (n Round) Evaluate(ctx context.Context, r *protocol.Record) (state.BidState, *execution.Candidate, protocol.ResultBody, error) {
	var zero state.BidState
	body, err := n.DecisionBody(r)
	if err != nil {
		return zero, nil, body, err
	}
	start, end, err := n.RevealWindow(r)
	if err != nil {
		return zero, nil, body, err
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return zero, nil, body, err
	}
	native, candidate, predicate, fault, err := n.evaluateReplay(ctx, &inputs, r.KeyRevealWitnesses, start, end, false)
	body.Predicate, body.Recovery.KeyRevealFault = predicate, fault
	if err == nil && predicate == 0 && len(inputs.OriginalInput) != 0 {
		body.ExecutionHash = candidate.Block.Hash()
	}
	return native, candidate, body, err
}

func (n Round) evaluateReplay(ctx context.Context, r *protocol.ReplayRecord, witnesses []protocol.KeyRevealSidecar, start, end uint64, finalized bool) (state.BidState, *execution.Candidate, uint8, *protocol.KeyRevealFaultLocator, error) {
	var zero state.BidState
	if r.Header.Time < start {
		return zero, nil, 0, nil, errors.New("result before authorized window")
	}
	kind := protocol.CommitResult(r.Header.Kind)
	if len(r.OriginalInput) == 0 {
		if kind != 0 && kind != protocol.NoReveal || r.Header.Time < end {
			return zero, nil, 0, nil, errors.New("missing timely delivery judgment")
		}
		next, err := n.Native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, r.Header.Time, protocol.NoReveal)
		return next, nil, 0, nil, err
	}
	transition, predicate, fault, err := n.checkReplayCandidate(ctx, r, witnesses, finalized)
	if err != nil {
		return zero, nil, 0, nil, err
	}
	if predicate == 0 {
		if kind != 0 && kind != protocol.Normal {
			return zero, nil, 0, nil, errors.New("valid candidate claimed invalid")
		}
		return transition.Native, transition.Execution, 0, nil, nil
	}
	if kind != 0 && kind != protocol.InvalidPayload {
		return zero, nil, 0, nil, errors.New("signed candidate violates registered predicate")
	}
	var candidate *execution.Candidate
	if transition != nil {
		candidate = transition.Execution
	}
	next, err := n.Native.ApplyDiscipline(r.Winner.Bid.SequencerIndex, r.Header.Time, protocol.InvalidPayload)
	return next, candidate, predicate, fault, err
}

// CheckCandidate evaluates the committed bytes. Evaluate authenticates the
// auction, winning bid and delivery window before applying any penalty.
func (n Round) CheckCandidate(ctx context.Context, r *protocol.Record) (*CandidateTransition, uint8, error) {
	inputs, err := r.ReplayInputs()
	if err != nil {
		return nil, 0, err
	}
	transition, predicate, _, err := n.checkReplayCandidate(ctx, &inputs, r.KeyRevealWitnesses, false)
	return transition, predicate, err
}

func (n Round) checkReplayCandidate(ctx context.Context, r *protocol.ReplayRecord, witnesses []protocol.KeyRevealSidecar, finalized bool) (*CandidateTransition, uint8, *protocol.KeyRevealFaultLocator, error) {
	if uint64(len(r.OriginalInput)) != r.Winner.Descriptor.OriginalByteLength || protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput) != r.Winner.Descriptor {
		return nil, 0, nil, errors.New("unattributable reveal bytes")
	}
	var input protocol.Input
	if protocol.UnmarshalSSZ(&input, r.OriginalInput) != nil {
		return nil, InvalidCandidateSSZ, nil, nil //nolint:nilerr // The committed malformed bytes establish predicate 1.
	}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		return nil, 0, nil, err
	}
	if !bytes.Equal(raw, r.OriginalInput) {
		return nil, InvalidCandidateSSZ, nil, nil
	}
	var request state.RequestContext
	if finalized {
		_, fault, openErr := r.Body.Evidence()
		if openErr != nil {
			return nil, 0, nil, openErr
		}
		request = n.newRequestContext()
		err = request.ApplyFinalizedKeyReveals(input.KeyReveals, fault)
	} else {
		request, err = n.keyRequestContext(input.KeyReveals, witnesses)
	}
	if fault, ok := errors.AsType[*state.KeyRevealFault](err); ok {
		return nil, InvalidKeyReveal, &fault.Locator, nil
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if r.Body.Predicate == InvalidKeyReveal {
		return nil, 0, nil, errors.New("key reveal penalty lacks an invalid reveal")
	}
	if input.BidGwei != r.Winner.Bid.Amount {
		return nil, 0, nil, errors.New("candidate quote differs")
	}
	t, err := n.preExecuteNormal(ctx, &r.Open, r.Winner.Bid.SequencerIndex, &input, request)
	if err != nil {
		return nil, 0, nil, err
	}
	if t.Execution.Block.Hash() != r.Winner.Bid.ExecutionHash {
		return t, InvalidExecutionHash, nil, nil
	}
	return t, 0, nil, nil
}

func (n Round) Finalize(r *protocol.Record, native state.BidState, c *execution.Candidate, body protocol.ResultBody, now uint64) (protocol.ResultHeader, error) {
	bodyRoot, err := body.BodyRoot()
	if err != nil {
		return protocol.ResultHeader{}, err
	}
	return n.finalizeReplay(&r.Open, &r.Selection, r.Header.Kind, native, c, bodyRoot, now)
}

func (n Round) finalizeReplay(open *protocol.Open, selected *protocol.Selection, kind uint8, native state.BidState, c *execution.Candidate, bodyRoot common.Hash, now uint64) (protocol.ResultHeader, error) {
	if now <= n.Head.Time || (protocol.CommitResult(kind) == protocol.Normal && now < open.ExecutionTime) || now < selected.SignedTime {
		return protocol.ResultHeader{}, errors.New("result below time gate")
	}
	hash := n.Head.ExecutionHash
	if protocol.CommitResult(kind) == protocol.Normal {
		hash = c.Block.Hash()
	}
	return protocol.ResultHeader{NetworkID: n.Image.ConsensusProfile().Instance, Kind: kind, Height: open.Height, Time: now, ParentID: n.Head.BlockID, ConsensusRoot: common.Hash(native.Tree.Root()), ExecutionHash: hash, BodyRoot: bodyRoot}, nil
}

func Better(a, b protocol.SignedBid) bool {
	return a.Bid.Amount > b.Bid.Amount || a.Bid.Amount == b.Bid.Amount && a.Bid.SequencerIndex < b.Bid.SequencerIndex
}

func RecoveryNotice(r *protocol.Record, round, now uint64) (protocol.RecoveryNotice, error) {
	return recoveryNotice(&r.Open, &r.Selection, round, now)
}

func recoveryNotice(open *protocol.Open, selected *protocol.Selection, round, now uint64) (protocol.RecoveryNotice, error) {
	if round == 0 || now > math.MaxUint64-noticeLeadSeconds-open.RevealWindow {
		return protocol.RecoveryNotice{}, errors.New("recovery clock or round overflow")
	}
	sel, err := selected.SelectionID()
	if err != nil {
		return protocol.RecoveryNotice{}, err
	}
	start := now + noticeLeadSeconds
	return protocol.RecoveryNotice{NetworkInstanceID: protocol.NetworkInstanceID(open.Instance), H: protocol.ConsensusHeight(open.Height), ParentConsensusBlockID: protocol.BlockID(open.Parent.BlockID), AuctionID: protocol.Hash(selected.AuctionID), SelectionID: protocol.Hash(sel), SourceProtocolProfileID: protocol.ProtocolProfileID(open.ProtocolProfile), RecoveryRound: round, NoticeTime: now, WindowStart: start, RevealDeadline: start + open.RevealWindow, FrozenRecoveryParametersID: protocol.RecoveryParametersID(noticeLeadSeconds, open.RevealWindow), ReasonCode: interruptedDelivery}, nil
}

func (n Round) RevealWindow(r *protocol.Record) (uint64, uint64, error) {
	d := r.Body.Recovery
	if d.DecisionRecoveryRound == 0 && d.ActualRecoveryNotice == nil {
		return r.Selection.SignedTime, r.Selection.RevealDeadline, nil
	}
	signed := d.ActualRecoveryNotice
	if signed == nil || len(signed.OriginalHeightValidatorSignature) == 0 {
		return 0, 0, errors.New("invalid recovery authorization")
	}
	start, end, err := recoveryWindow(&r.Open, &r.Selection, d.DecisionRecoveryRound, &signed.Notice)
	if err != nil {
		return 0, 0, err
	}
	if err := verifyRoundSignature(n, protocol.NoticeSigning, &signed.Notice, protocol.NativeSignature(signed.OriginalHeightValidatorSignature), n.Native.ValidatorKey); err != nil {
		return 0, 0, err
	}
	return start, end, nil
}

func recoveryWindow(open *protocol.Open, selected *protocol.Selection, round uint64, notice *protocol.RecoveryNotice) (uint64, uint64, error) {
	if round == 0 && notice == nil {
		return selected.SignedTime, selected.RevealDeadline, nil
	}
	if notice == nil || notice.NoticeTime < selected.SignedTime {
		return 0, 0, errors.New("invalid recovery authorization")
	}
	want, err := recoveryNotice(open, selected, round, notice.NoticeTime)
	if err != nil || want != *notice {
		return 0, 0, errors.New("notice differs from selected context")
	}
	return want.WindowStart, want.RevealDeadline, nil
}
