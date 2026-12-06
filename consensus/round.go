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
	MaxCandidateBytes = 1 << 20

	BidWindowSeconds       = 2
	SelectionWindowSeconds = 1
	revealWindowSeconds    = 2
)
const (
	InvalidCandidateSSZ uint8 = iota + 1
	InvalidExecutionHash
	InvalidKeyReveal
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
	Frozen             execution.NormalContext
	Published          l1source.Anchor
	AppliedPublication common.Hash
	CollectWitness     bool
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
	if err := protocol.SignaturePolicyFor(proto).Validate(validatorKey); err != nil {
		return protocol.Open{}, err
	}
	contextID, err := protocol.HeightContext(head, proto, exec)
	if err != nil {
		return protocol.Open{}, err
	}
	return protocol.Open{ValidatorKeyID: validatorKey.ID(protocol.NetworkInstanceID(image.ConsensusProfile().Instance)), Instance: image.ConsensusProfile().Instance, ProtocolProfile: proto, ExecutionProfile: exec, Parent: head, Height: head.H + 1, Attempt: attempt, OpenTime: start, ExecutionTime: executionTime, BidDeadline: start + BidWindowSeconds, SelectionDeadline: start + BidWindowSeconds + SelectionWindowSeconds, RevealWindow: revealWindowSeconds, Pacing: 1, PublicationPlan: publication, HeightContext: contextID, MaxCandidateBytes: MaxCandidateBytes}, nil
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

func (n Round) Admit(r *protocol.Record) (common.Hash, error) {
	err := n.ValidateOpen(r.Open)
	if err != nil {
		return common.Hash{}, err
	}
	if err = protocol.VerifySignature(n.SignaturePolicy(), protocol.OpenSigning, &r.Open, r.OpenSignature, n.Native.ValidatorKey); err != nil {
		return common.Hash{}, err
	}
	return n.AdmitEntries(r)
}

func (n Round) AdmitEntries(r *protocol.Record) (common.Hash, error) {
	id, err := r.Open.AuctionID()
	if err != nil {
		return common.Hash{}, err
	}
	entries := append([]protocol.SignedBid{{Bid: r.Bid, Signature: r.BidSignature, Descriptor: r.Descriptor}}, r.OtherBids...)
	set := protocol.BidSet{Entries: make([]common.Hash, len(entries))}
	seen := make(map[uint64]bool)
	for i, entry := range entries {
		if err := n.ValidateEntry(&r.Open, id, entry); err != nil {
			return common.Hash{}, err
		}
		if seen[entry.Bid.SequencerIndex] || i > 0 && !Better(entries[i-1], entry) {
			return common.Hash{}, errors.New("duplicate or unordered bid")
		}
		seen[entry.Bid.SequencerIndex] = true
		set.Entries[i], err = entry.Bid.BidID()
		if err != nil {
			return common.Hash{}, err
		}
	}
	return protocol.HashTreeRoot(&set)
}

func (n Round) ValidateEntry(o *protocol.Open, id common.Hash, entry protocol.SignedBid) error {
	b, d := entry.Bid, entry.Descriptor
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
	if b.SequencerKeyID != member.Key.ID(protocol.NetworkInstanceID(o.Instance)) {
		return errors.New("bid KeyID differs from parent binding")
	}
	if err := protocol.VerifySignature(n.SignaturePolicy(), protocol.BidSigning, &b, entry.Signature, member.Key); err != nil {
		return err
	}
	return nil
}

func (n Round) Selection(r *protocol.Record, set common.Hash, now uint64) (protocol.Selection, error) {
	if now < r.Open.BidDeadline || now > r.Open.SelectionDeadline {
		return protocol.Selection{}, errors.New("selection outside deadline")
	}
	winner, err := r.Bid.BidID()
	if err != nil {
		return protocol.Selection{}, err
	}
	return protocol.Selection{AuctionID: r.Bid.AuctionID, BidSetRoot: set, WinningBid: winner, SignedTime: now, RevealDeadline: now + r.Open.RevealWindow}, nil
}

func (n Round) VerifySelection(r *protocol.Record, set common.Hash) error {
	selected, err := n.Selection(r, set, r.Selection.SignedTime)
	if err != nil {
		return err
	}
	if selected != r.Selection {
		return errors.New("selection differs from winner or deadline")
	}
	return protocol.VerifySignature(n.SignaturePolicy(), protocol.SelectionSigning, &selected, r.SelectionSignature, n.Native.ValidatorKey)
}

func (n Round) DecisionBody(r *protocol.Record) (protocol.ResultBody, error) {
	set, err := n.Admit(r)
	if err != nil {
		return protocol.ResultBody{}, err
	}
	if err = n.VerifySelection(r, set); err != nil {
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
	return protocol.ResultBody{OpenRoot: openRoot, BidSetRoot: set, SelectionRoot: selectedRoot, Payload: common.Hash(r.Bid.Payload), ExecutionHash: n.Head.ExecutionHash, DAGasPrice: n.DAPrice(), Recovery: r.Body.Recovery}, nil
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
	if r.Header.Time < start {
		return zero, nil, body, errors.New("result before authorized window")
	}
	kind := protocol.CommitResult(r.Header.Kind)
	if len(r.OriginalInput) == 0 {
		if kind != 0 && kind != protocol.NoReveal || r.Header.Time < end {
			return zero, nil, body, errors.New("missing timely delivery judgment")
		}
		next, err := n.Native.ApplyDiscipline(r.Bid.SequencerIndex, r.Header.Time, protocol.NoReveal)
		return next, nil, body, err
	}
	transition, predicate, err := n.CheckCandidate(ctx, r)
	if err != nil {
		return zero, nil, body, err
	}
	body.Predicate = predicate
	if predicate == 0 {
		if kind != 0 && kind != protocol.Normal {
			return zero, nil, body, errors.New("valid candidate claimed invalid")
		}
		body.ExecutionHash = transition.Execution.Block.Hash()
		return transition.Native, transition.Execution, body, nil
	}
	if kind != 0 && kind != protocol.InvalidPayload {
		return zero, nil, body, errors.New("signed candidate violates registered predicate")
	}
	var candidate *execution.Candidate
	if transition != nil {
		candidate = transition.Execution
	}
	next, err := n.Native.ApplyDiscipline(r.Bid.SequencerIndex, r.Header.Time, protocol.InvalidPayload)
	return next, candidate, body, err
}

// CheckCandidate evaluates the committed bytes. Evaluate authenticates the
// auction, winning bid and delivery window before applying any penalty.
func (n Round) CheckCandidate(ctx context.Context, r *protocol.Record) (*CandidateTransition, uint8, error) {
	if uint64(len(r.OriginalInput)) != r.Descriptor.OriginalByteLength || protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, r.OriginalInput) != r.Descriptor {
		return nil, 0, errors.New("unattributable reveal bytes")
	}
	var input protocol.Input
	if protocol.UnmarshalSSZ(&input, r.OriginalInput) != nil {
		return nil, InvalidCandidateSSZ, nil //nolint:nilerr // The committed malformed bytes establish predicate 1.
	}
	raw, err := protocol.MarshalSSZ(&input)
	if err != nil {
		return nil, 0, err
	}
	if !bytes.Equal(raw, r.OriginalInput) {
		return nil, InvalidCandidateSSZ, nil
	}
	request, err := n.keyRequestContext(input.KeyReveals)
	if errors.Is(err, state.ErrInvalidKeyReveal) {
		return nil, InvalidKeyReveal, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if protocol.CommitResult(r.Header.Kind) == protocol.InvalidPayload && r.Body.Predicate == InvalidKeyReveal {
		return nil, 0, errors.New("key reveal penalty lacks an invalid reveal")
	}
	if input.BidGwei != r.Bid.Amount {
		return nil, 0, errors.New("candidate quote differs")
	}
	t, err := n.preExecuteNormal(ctx, &r.Open, r.Bid.SequencerIndex, &input, request)
	if err != nil {
		return nil, 0, err
	}
	if t.Execution.Block.Hash() != r.Bid.ExecutionHash {
		return t, InvalidExecutionHash, nil
	}
	return t, 0, nil
}

func (n Round) Finalize(r *protocol.Record, native state.BidState, c *execution.Candidate, body protocol.ResultBody, now uint64) (protocol.ResultHeader, error) {
	if now <= n.Head.Time || (protocol.CommitResult(r.Header.Kind) == protocol.Normal && now < r.Open.ExecutionTime) || now < r.Selection.SignedTime {
		return protocol.ResultHeader{}, errors.New("result below time gate")
	}
	bodyRoot, err := body.BodyRoot()
	if err != nil {
		return protocol.ResultHeader{}, err
	}
	e, executionRoot, hash := n.Head.E, n.Head.ExecutionRoot, n.Head.ExecutionHash
	if protocol.CommitResult(r.Header.Kind) == protocol.Normal {
		e, executionRoot, hash = c.Block.NumberU64(), c.Block.Root(), c.Block.Hash()
	}
	return protocol.ResultHeader{Instance: n.Image.ConsensusProfile().Instance, ProtocolProfile: r.Open.ProtocolProfile, ExecutionProfile: r.Open.ExecutionProfile, Kind: r.Header.Kind, Height: r.Open.Height, Slot: r.Open.Height, ExecutionHeight: e, Time: now, ParentID: n.Head.BlockID, ParentRoot: n.Head.ConsensusRoot, ConsensusRoot: common.Hash(native.Tree.Root()), ExecutionRoot: executionRoot, ExecutionHash: hash, BodyRoot: bodyRoot}, nil
}

func Better(a, b protocol.SignedBid) bool {
	return a.Bid.Amount > b.Bid.Amount || a.Bid.Amount == b.Bid.Amount && a.Bid.SequencerIndex < b.Bid.SequencerIndex
}

func RecoveryNotice(r *protocol.Record, round, now uint64) (protocol.RecoveryNotice, error) {
	if round == 0 || now > math.MaxUint64-noticeLeadSeconds-r.Open.RevealWindow {
		return protocol.RecoveryNotice{}, errors.New("recovery clock or round overflow")
	}
	sel, err := r.Selection.SelectionID()
	if err != nil {
		return protocol.RecoveryNotice{}, err
	}
	start := now + noticeLeadSeconds
	return protocol.RecoveryNotice{NetworkInstanceID: protocol.NetworkInstanceID(r.Open.Instance), H: protocol.ConsensusHeight(r.Open.Height), ParentConsensusBlockID: protocol.BlockID(r.Open.Parent.BlockID), AuctionID: protocol.Hash(r.Selection.AuctionID), SelectionID: protocol.Hash(sel), SourceProtocolProfileID: protocol.ProtocolProfileID(r.Open.ProtocolProfile), RecoveryRound: round, NoticeTime: now, WindowStart: start, RevealDeadline: start + r.Open.RevealWindow, FrozenRecoveryParametersID: protocol.RecoveryParametersID(noticeLeadSeconds, r.Open.RevealWindow), ReasonCode: interruptedDelivery}, nil
}

func (n Round) RevealWindow(r *protocol.Record) (uint64, uint64, error) {
	d := r.Body.Recovery
	if d.DecisionRecoveryRound == 0 && d.ActualRecoveryNotice == nil {
		return r.Selection.SignedTime, r.Selection.RevealDeadline, nil
	}
	s := d.ActualRecoveryNotice
	if s == nil || len(s.OriginalHeightValidatorSignature) == 0 || s.Notice.NoticeTime < r.Selection.SignedTime {
		return 0, 0, errors.New("invalid recovery authorization")
	}
	want, err := RecoveryNotice(r, d.DecisionRecoveryRound, s.Notice.NoticeTime)
	if err != nil || want != s.Notice {
		return 0, 0, errors.New("notice differs from selected context")
	}
	if err = protocol.VerifySignature(n.SignaturePolicy(), protocol.NoticeSigning, &want, protocol.NativeSignature(s.OriginalHeightValidatorSignature), n.Native.ValidatorKey); err != nil {
		return 0, 0, err
	}
	return want.WindowStart, want.RevealDeadline, nil
}
