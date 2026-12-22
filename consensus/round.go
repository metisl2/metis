package consensus

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/execution"
	"github.com/metisl2/metis/genesis"
	"github.com/metisl2/metis/l1source"
	"github.com/metisl2/metis/protocol"
	"github.com/metisl2/metis/state"
)

const (
	BidWindowSeconds       = 2
	SelectionWindowSeconds = 1
	revealWindowSeconds    = 2
)
const (
	InvalidCandidateSSZ       = protocol.InvalidCandidateSSZPredicate
	InvalidExecutionHash      = protocol.InvalidExecutionHashPredicate
	InvalidKeyReveal          = protocol.InvalidKeyRevealPredicate
	InvalidTransactionCount   = protocol.InvalidTransactionCountPredicate
	InvalidExecutionBlockSize = protocol.InvalidExecutionBlockSizePredicate
)

// Round evaluates one auction against its authenticated parent.
type Round struct {
	Head               protocol.Head
	Native             *state.BidState
	Image              *genesis.Image
	Chain              core.ChainContext
	Planned            func(common.Hash) (l1source.Anchor, error)
	ParentPublication  common.Hash
	Candidates         execution.CandidateSource
	PublicKey          func(protocol.KeyRecord) ([]byte, error)
	Frozen             execution.NormalContext
	Published          l1source.Anchor
	AppliedPublication common.Hash
}

func (n Round) signingKey(record protocol.KeyRecord) (protocol.SigningKey, error) {
	key, err := record.Resolve(protocol.NetworkInstanceID(n.Image.NetworkInstanceID()), n.PublicKey)
	if err != nil {
		return key, errors.Join(protocol.ErrPublicKeyUnavailable, err)
	}
	return key, nil
}

func verifyRoundSignature[T any](n Round, executionTime uint64, purpose protocol.SigningPurpose, value *T, sig protocol.NativeSignature, record protocol.KeyRecord) error {
	key, err := n.signingKey(record)
	if err != nil {
		return err
	}
	return protocol.VerifySignature(n.SignaturePolicyAt(executionTime), purpose, value, sig, key)
}

func (n Round) VerifyOpen(o *protocol.SignedOpen) error {
	return verifyRoundSignature(n, o.Open.ExecutionTime, protocol.OpenSigning, &o.Open, o.Signature, n.Native.ValidatorKey)
}

func (n Round) SignaturePolicyAt(executionTime uint64) protocol.SignaturePolicy {
	return n.Image.Schedule.RulesAt(executionTime).Signing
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

func NewBuildContext(head protocol.Head, validatorKey protocol.KeyRecord, image *genesis.Image, parent *types.Header, publication common.Hash, start, maxBytes uint64) (protocol.BuildContext, error) {
	if head.H == math.MaxUint64 || start < head.Time || start == math.MaxUint64 {
		return protocol.BuildContext{}, errOpenTime
	}
	if maxBytes < protocol.MinCandidateBytes || maxBytes > protocol.MaxCandidateBytes || parent == nil || parent.Number == nil || !parent.Number.IsUint64() || parent.Number.Uint64() != head.E || parent.Root != head.ExecutionRoot || parent.Hash() != head.ExecutionHash || parent.Time == math.MaxUint64 {
		return protocol.BuildContext{}, errors.New("execution parent unavailable")
	}
	executionTime, err := protocol.ExecutionTime(parent.Time, start)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	proto, err := image.Schedule.RequireVersion(executionTime)
	if err != nil {
		return protocol.BuildContext{}, err
	}
	if !image.Schedule.Rules(proto).Signing.Allows(validatorKey.Algorithm) || validatorKey.KeyID == (protocol.Hash{}) {
		return protocol.BuildContext{}, errors.New("invalid validator key commitment")
	}

	return protocol.BuildContext{ValidatorKeyID: validatorKey.KeyID, NetworkInstanceID: image.NetworkInstanceID(), ProtocolVersion: proto, Parent: head, Height: head.H + 1, OpenTime: start, ExecutionTime: executionTime, Pacing: 1, PublicationPlan: publication, MaxCandidateBytes: maxBytes}, nil
}

func Open(head protocol.Head, validatorKey protocol.KeyRecord, image *genesis.Image, parent *types.Header, publication common.Hash, start, attempt, maxBytes uint64) (protocol.Open, error) {
	c, err := NewBuildContext(head, validatorKey, image, parent, publication, start, maxBytes)
	if err != nil {
		return protocol.Open{}, err
	}
	return AuctionOpen(c, attempt)
}

func AuctionOpen(c protocol.BuildContext, attempt uint64) (protocol.Open, error) {
	if attempt == 0 || c.OpenTime > math.MaxUint64-8 {
		return protocol.Open{}, errOpenTime
	}
	return protocol.Open{ValidatorKeyID: c.ValidatorKeyID, NetworkInstanceID: c.NetworkInstanceID, ProtocolVersion: c.ProtocolVersion, Parent: c.Parent, Height: c.Height, Attempt: attempt, OpenTime: c.OpenTime, ExecutionTime: c.ExecutionTime, BidDeadline: c.OpenTime + BidWindowSeconds, SelectionDeadline: c.OpenTime + BidWindowSeconds + SelectionWindowSeconds, RevealWindow: revealWindowSeconds, Pacing: c.Pacing, PublicationPlan: c.PublicationPlan, MaxCandidateBytes: c.MaxCandidateBytes}, nil
}

var errOpenMismatch = errors.New("auction Open differs from frozen parent or active rules")

var errOpenByteLimit = errors.New("Open differs from parent byte limit")

var errOpenTime = errors.New("invalid Open height or time")

// ValidateOpenEnvelope returns the execution parent used to reconstruct the Open.
func (n Round) ValidateOpenEnvelope(o protocol.Open) (*types.Header, error) {
	if err := n.Image.Schedule.CheckOpen(&o); err != nil {
		return nil, err
	}
	parent := n.Chain.CurrentHeader()
	if parent == nil {
		return nil, errors.New("execution parent unavailable")
	}
	if err := n.Native.Execution.Validate(parent.GasLimit); err != nil {
		return nil, err
	}
	expected, err := Open(n.Head, n.Native.ValidatorKey, n.Image, parent, o.PublicationPlan, o.OpenTime, o.Attempt, n.Native.Execution.MaxCandidateBytes)
	if err != nil {
		return nil, err
	}
	if o.MaxCandidateBytes != expected.MaxCandidateBytes {
		return nil, errOpenByteLimit
	}
	if expected != o {
		return nil, errOpenMismatch
	}
	return parent, nil
}

func (n Round) ValidateOpen(o protocol.Open) (*types.Header, error) {
	parent, err := n.ValidateOpenEnvelope(o)
	if err != nil {
		return nil, err
	}
	return n.validatePlan(o.Context(), parent)
}

func (n Round) validatePlan(o protocol.BuildContext, parent *types.Header) (*types.Header, error) {
	child, err := n.Planned(o.PublicationPlan)
	if err != nil {
		return nil, err
	}
	if o.PublicationPlan != n.ParentPublication {
		if child.Number <= n.Published.Number {
			return nil, l1source.ErrNotSuccessor
		}
		root, err := n.Image.UpdateRoot(o, child)
		if err != nil || root != o.PublicationPlan {
			return nil, errors.Join(err, errors.New("UPDATE differs from Open authentication rules"))
		}
	}
	return parent, nil
}

// invalidDecision identifies inconsistent auction evidence independently
// of errors reading the parent, public keys or execution state.
type invalidDecision struct{ error }

func (e invalidDecision) Unwrap() error { return e.error }

func (n Round) Admit(r *protocol.Record) error {
	_, err := n.ValidateOpen(r.Open)
	if err != nil {
		return err
	}

	err = n.validateWinner(r)
	if err != nil && !errors.Is(err, protocol.ErrPublicKeyUnavailable) {
		return invalidDecision{err}
	}
	return err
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
	return verifyRoundSignature(n, o.ExecutionTime, protocol.BidSigning, &b, entry.Signature, n.Native.Members[b.SequencerIndex].Key)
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
	if now < open.BidDeadline || now > open.SelectionDeadline || now > math.MaxUint64-open.RevealWindow {
		return protocol.Selection{}, errors.New("selection outside deadline")
	}
	winner, err := bid.BidID()
	if err != nil {
		return protocol.Selection{}, err
	}
	return protocol.Selection{AuctionID: bid.AuctionID, WinningBid: winner, SignedTime: now, RevealDeadline: now + open.RevealWindow}, nil
}

func VerifySelection(open protocol.Open, winner protocol.Bid, observed protocol.Selection) error {
	selected, err := selection(&open, &winner, observed.SignedTime)
	if err != nil {
		return err
	}
	if selected != observed {
		return errors.New("selection differs from winner or deadline")
	}
	return nil
}

func (n Round) DecisionBody(r *protocol.Record) (protocol.AuctionDecision, error) {
	err := n.Admit(r)
	if err != nil {
		return protocol.AuctionDecision{}, err
	}
	if err = VerifySelection(r.Open, r.Winner.Bid, r.Selection); err != nil {
		return protocol.AuctionDecision{}, invalidDecision{err}
	}
	return protocol.AuctionDecision{DecisionWindowStart: r.Decision.DecisionWindowStart}, nil
}

// A signed record authenticates the sidecars themselves. Conditional
// replay instead checks the committed outcome against the parent state.
type revealCheck func(*state.RequestContext, []protocol.KeyRevealCommitment, *protocol.KeyRevealFaultLocator) error

func signedReveals(witnesses []protocol.KeyRevealSidecar) revealCheck {
	return func(c *state.RequestContext, reveals []protocol.KeyRevealCommitment, _ *protocol.KeyRevealFaultLocator) error {
		return c.AuthenticateKeyRevealCommitments(reveals, witnesses)
	}
}

func (n Round) Evaluate(ctx context.Context, r *protocol.Record) (state.BidState, *execution.Candidate, protocol.AuctionDecision, error) {
	var zero state.BidState
	if r.Validator != nil {
		replay, err := r.ReplayInputs()
		if err != nil {
			return zero, nil, protocol.AuctionDecision{}, err
		}
		native, c, err := n.evaluateValidator(ctx, &replay, signedReveals(r.KeyRevealWitnesses))
		return native, c, protocol.AuctionDecision{}, err
	}
	body, err := n.DecisionBody(r)
	if err != nil {
		return zero, nil, body, err
	}
	start := body.DecisionWindowStart
	end, err := protocol.DecisionDeadline(r.Open, r.Selection, start)
	if err != nil {
		return zero, nil, body, err
	}
	inputs, err := r.ReplayInputs()
	if err != nil {
		return zero, nil, body, err
	}
	native, candidate, predicate, fault, err := n.evaluateReplay(ctx, &inputs, signedReveals(r.KeyRevealWitnesses), start, end)
	body.Predicate = predicate
	if fault != nil {
		body.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: *fault}
	}

	return native, candidate, body, err
}

func (n Round) evaluateReplay(ctx context.Context, r *protocol.ReplayRecord, check revealCheck, start, end uint64) (state.BidState, *execution.Candidate, uint8, *protocol.KeyRevealFaultLocator, error) {
	production, _ := r.Auction()
	var zero state.BidState
	if r.Header.Time < start {
		return zero, nil, 0, nil, invalidDecision{errors.New("result before authorized window")}
	}
	kind := protocol.CommitResult(r.Header.Kind)
	if len(r.OriginalInput) == 0 {
		if kind != 0 && kind != protocol.NoReveal || r.Header.Time < end {
			return zero, nil, 0, nil, invalidDecision{errors.New("missing timely delivery judgment")}
		}
		next, err := n.Native.ApplyDiscipline(production.Winner.Bid.SequencerIndex, production.Winner.Bid.Amount, r.Header.Time, protocol.NoReveal)
		return next, nil, 0, nil, err
	}
	transition, predicate, fault, err := n.checkReplayCandidate(ctx, r, check)
	if err != nil {
		return zero, nil, 0, nil, err
	}
	if predicate == 0 {
		if kind != 0 && kind != protocol.Normal {
			return zero, nil, 0, nil, invalidDecision{errors.New("valid candidate claimed invalid")}
		}
		return transition.Native, transition.Execution, 0, nil, nil
	}
	if kind != 0 && kind != protocol.InvalidPayload {
		return zero, nil, 0, nil, invalidDecision{errors.New("signed candidate violates registered predicate")}
	}
	var candidate *execution.Candidate
	if transition != nil {
		candidate = transition.Execution
	}
	next, err := n.Native.ApplyDiscipline(production.Winner.Bid.SequencerIndex, production.Winner.Bid.Amount, r.Header.Time, protocol.InvalidPayload)
	return next, candidate, predicate, fault, err
}

// CheckCandidate evaluates the committed bytes. Evaluate authenticates the
// auction, winning bid and delivery window before applying any penalty.
func (n Round) CheckCandidate(ctx context.Context, r *protocol.Record) (*CandidateTransition, uint8, error) {
	inputs, err := r.ReplayInputs()
	if err != nil {
		return nil, 0, err
	}
	transition, predicate, _, err := n.checkReplayCandidate(ctx, &inputs, signedReveals(r.KeyRevealWitnesses))
	return transition, predicate, err
}

// decodeCandidate checks the bound original bytes before any sidecar is needed.
func (n Round) decodeCandidate(original []byte) (protocol.CandidateInput, uint8, error) {
	var input protocol.CandidateInput
	if protocol.UnmarshalSSZ(&input, original) != nil {
		return input, InvalidCandidateSSZ, nil //nolint:nilerr // The committed malformed bytes establish predicate 1.
	}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		return input, 0, err
	}
	if !bytes.Equal(raw, original) {
		return input, InvalidCandidateSSZ, nil
	}
	if uint64(len(input.Transactions)) > n.Native.Execution.MaxTransactions {
		return input, InvalidTransactionCount, nil
	}
	return input, 0, nil
}

func (n Round) checkReplayCandidate(ctx context.Context, r *protocol.ReplayRecord, check revealCheck) (*CandidateTransition, uint8, *protocol.KeyRevealFaultLocator, error) {
	production, _ := r.Auction()
	if uint64(len(r.OriginalInput)) != production.Winner.Descriptor.OriginalByteLength || protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput) != production.Winner.Descriptor {
		return nil, 0, nil, invalidDecision{errors.New("unattributable reveal bytes")}
	}
	input, predicate, err := n.decodeCandidate(r.OriginalInput)
	if err != nil || predicate != 0 {
		return nil, predicate, nil, err
	}
	request := n.newRequestContext(production.Open.ExecutionTime)
	claimed, err := production.Decision.KeyRevealFault()
	if err != nil {
		return nil, 0, nil, err
	}
	err = check(&request, input.KeyReveals, claimed)
	if fault, ok := errors.AsType[*state.KeyRevealFault](err); ok {
		return nil, InvalidKeyReveal, &fault.Locator, nil
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if production.Decision.Predicate == InvalidKeyReveal {
		return nil, 0, nil, errors.New("key reveal penalty lacks an invalid reveal")
	}
	t, err := n.preExecuteNormal(ctx, production.Open.Context(), FixedBid(production.Winner.Bid.SequencerIndex, production.Winner.Bid.Amount), &input, request)
	if _, oversized := errors.AsType[*execution.BlockSizeError](err); oversized && t != nil {
		return t, InvalidExecutionBlockSize, nil, nil
	}
	if err != nil {
		return nil, 0, nil, err
	}
	if t.Execution.Block.Hash() != production.Winner.Bid.ExecutionHash {
		return t, InvalidExecutionHash, nil, nil
	}
	return t, 0, nil, nil
}

func (n Round) Finalize(r *protocol.Record, native state.BidState, c *execution.Candidate, body protocol.AuctionDecision, now uint64) (protocol.ResultHeader, error) {
	draft := *r
	draft.Decision = body
	bodyRoot, err := draft.BodyRoot()
	if err != nil {
		return protocol.ResultHeader{}, err
	}
	return n.finalizeReplay(r.BuildContext(), r.Selection.SignedTime, r.Header.Kind, native, c, bodyRoot, now)
}

func (n Round) finalizeReplay(open protocol.BuildContext, selectedAt uint64, kind uint8, native state.BidState, c *execution.Candidate, bodyRoot common.Hash, now uint64) (protocol.ResultHeader, error) {
	if now <= n.Head.Time || now < open.ExecutionTime || now < selectedAt {
		return protocol.ResultHeader{}, errors.New("result below time gate")
	}
	hash := n.Head.ExecutionHash
	if protocol.CommitResult(kind) == protocol.Normal {
		hash = c.Block.Hash()
	}
	return protocol.ResultHeader{NetworkInstanceID: n.Image.NetworkInstanceID(), Kind: kind, Height: open.Height, Time: now, ExecutionTime: open.ExecutionTime, ParentID: n.Head.BlockID, ConsensusRoot: common.Hash(native.Tree.Root()), ExecutionHash: hash, BodyRoot: bodyRoot}, nil
}

func tieScore(parent common.Hash, height, index uint64) common.Hash {
	var suffix [16]byte
	binary.LittleEndian.PutUint64(suffix[:], height)
	binary.LittleEndian.PutUint64(suffix[8:], index)
	return crypto.Keccak256Hash([]byte("METIS_BID_TIE_V1"), parent[:], suffix[:])
}

func winsTie(i, j uint64, a, b common.Hash) bool {
	cmp := a.Cmp(b)
	return cmp < 0 || cmp == 0 && i < j
}

func RecoveryNotice(r *protocol.Record, round, now uint64) (protocol.RecoveryNotice, error) {
	return protocol.NewRecoveryNotice(r.Open, r.Selection, round, now)
}

func (n Round) RevealWindow(r *protocol.AuctionRecord) (uint64, uint64, error) {
	d := r.Recovery
	if d.RecoveryRound == 0 && d.Notice == nil {
		return r.Selection.SignedTime, r.Selection.RevealDeadline, nil
	}
	signed := d.Notice
	if signed == nil || len(signed.OriginalHeightValidatorSignature) == 0 {
		return 0, 0, errors.New("invalid recovery authorization")
	}
	want, err := protocol.NewRecoveryNotice(r.Open, r.Selection, d.RecoveryRound, signed.Notice.NoticeTime)
	if err != nil || want != signed.Notice {
		return 0, 0, errors.New("notice differs from selected context")
	}
	if err := verifyRoundSignature(n, r.Open.ExecutionTime, protocol.NoticeSigning, &signed.Notice, protocol.NativeSignature(signed.OriginalHeightValidatorSignature), n.Native.ValidatorKey); err != nil {
		return 0, 0, err
	}
	return want.WindowStart, want.RevealDeadline, nil
}
