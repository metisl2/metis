package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type Head struct {
	H, E, Time                                           uint64
	BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot common.Hash
}

type Open struct {
	ValidatorKeyID                                                                                 Hash
	NetworkInstanceID                                                                              common.Hash
	ProtocolVersion                                                                                ProtocolVersion
	Parent                                                                                         Head
	Height, Attempt, OpenTime, ExecutionTime, BidDeadline, SelectionDeadline, RevealWindow, Pacing uint64
	PublicationPlan                                                                                common.Hash
	MaxCandidateBytes                                                                              uint64
}

const (
	BidWindowSeconds       = 2
	SelectionWindowSeconds = 1
	revealWindowSeconds    = 2
	ResultPacingSeconds    = 1
)

var ErrOpenTime = errors.New("invalid Open height or time")

func (c BuildContext) AuctionOpen(attempt uint64) (Open, error) {
	if attempt == 0 || c.OpenTime > math.MaxUint64-8 {
		return Open{}, ErrOpenTime
	}
	return Open{ValidatorKeyID: c.ValidatorKeyID, NetworkInstanceID: c.NetworkInstanceID, ProtocolVersion: c.ProtocolVersion,
		Parent: c.Parent, Height: c.Height, Attempt: attempt, OpenTime: c.OpenTime, ExecutionTime: c.ExecutionTime,
		BidDeadline: c.OpenTime + BidWindowSeconds, SelectionDeadline: c.OpenTime + BidWindowSeconds + SelectionWindowSeconds,
		RevealWindow: revealWindowSeconds, Pacing: c.Pacing, PublicationPlan: c.PublicationPlan, MaxCandidateBytes: c.MaxCandidateBytes}, nil
}

func (o *Open) SelectBid(bid *Bid, now uint64) (Selection, error) {
	selection, _, err := o.selectBid(bid, now)
	return selection, err
}

func (o *Open) selectBid(bid *Bid, now uint64) (Selection, common.Hash, error) {
	if now < o.BidDeadline || now > o.SelectionDeadline || now > math.MaxUint64-o.RevealWindow {
		return Selection{}, common.Hash{}, errors.New("selection outside deadline")
	}
	root, err := HashTreeRoot(bid)
	if err != nil {
		return Selection{}, common.Hash{}, err
	}
	return Selection{AuctionID: bid.AuctionID, WinningBid: bidID(root), SignedTime: now, RevealDeadline: now + o.RevealWindow}, root, nil
}

// Quote is local to a bidding attempt. Only CandidateInput is delivered.
type Quote struct {
	BidGwei uint64
	CandidateInput
}
type CandidateInput struct {
	// Each element is an EIP-2718 signed transaction in canonical binary form.
	Transactions [][]byte              `ssz-max:"65536,1048576"`
	KeyReveals   []KeyRevealCommitment `ssz-max:"16"`
}

// CandidateDelivery carries canonical candidate bytes and detached PoP material.
// Only OriginalInput is described by the winning Bid.
type CandidateDelivery struct {
	OriginalInput      []byte             `ssz-max:"8388608"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

const MaxCandidateBytes = 8 << 20
const MaxCandidateTransactions = 65536
const MaxCandidateDeliveryBytes = MaxCandidateBytes + 2*4 + MaxKeyRevealsPerCandidate*(4+MaxKeyRevealSidecarBytes)

// DecodeDeliveryInput freezes the independently decoded field and its
// authenticated descriptor. The receiver timestamps it before Open.
func DecodeDeliveryInput(raw []byte, descriptor ObjectDescriptor) (CandidateBytes, []KeyRevealSidecar, error) {
	d, err := DecodeCandidateDelivery(raw, descriptor)
	if err != nil {
		return CandidateBytes{}, nil, err
	}
	return CandidateBytes{raw: d.OriginalInput, descriptor: descriptor}, d.KeyRevealWitnesses, nil
}

// SnapshotDelivery detaches a caller's input only after attribution.
func (d CandidateDelivery) SnapshotDelivery(descriptor ObjectDescriptor) (Candidate, error) {
	if !descriptor.MatchesCandidate(d.OriginalInput) {
		return Candidate{}, errors.New("unattributable delivery")
	}
	c, err := NewCandidate(d.OriginalInput)
	if err != nil {
		return Candidate{}, err
	}
	c.data.descriptor = descriptor
	return c, nil
}

// DecodeCandidateDelivery authenticates the original bytes before opening the
// independently framed witnesses. Malformed candidate bytes remain attributable.
func DecodeCandidateDelivery(raw []byte, descriptor ObjectDescriptor) (CandidateDelivery, error) {
	var delivery CandidateDelivery
	if len(raw) > MaxCandidateDeliveryBytes {
		return delivery, errors.New("candidate delivery exceeds envelope")
	}
	if err := UnmarshalSSZ(&delivery, raw); err != nil {
		return delivery, err
	}
	if DescribeObject(CandidateObject, NativeSSZ, delivery.OriginalInput) != descriptor {
		return delivery, errors.New("unattributable delivery")
	}
	return delivery, nil
}

type Bid struct {
	SequencerKeyID         Hash
	AuctionID              common.Hash
	SequencerIndex, Amount uint64
	Payload                Hash
	ExecutionHash          common.Hash
}
type Selection struct {
	AuctionID, WinningBid      common.Hash
	SignedTime, RevealDeadline uint64
}
type ResultHeader struct {
	NetworkInstanceID                                common.Hash
	Kind                                             uint8
	Height, Time, ExecutionTime                      uint64
	ParentID, ConsensusRoot, ExecutionHash, BodyRoot common.Hash
}

// SignedHeader is the installed result announcement shared by range and gossip.
type SignedHeader struct {
	Header    ResultHeader
	Signature NativeSignature `ssz-max:"65536"`
}
type Record struct {
	Validator          *ValidatorBuild
	Open               Open
	Winner             SignedBid
	Selection          Selection
	OriginalInput      []byte `ssz-max:"8388608"`
	Decision           AuctionDecision
	Header             ResultHeader
	Signature          NativeSignature    `ssz-max:"65536"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
	SignerKeys         []SigningKey       `ssz-max:"2"`
}

type SignedBid struct {
	Bid        Bid
	Signature  NativeSignature `ssz-max:"65536"`
	Descriptor ObjectDescriptor
}

func (b SignedBid) Clone() SignedBid {
	b.Signature = bytes.Clone(b.Signature)
	return b
}

type SignedOpen struct {
	Open      Open
	Signature NativeSignature `ssz-max:"65536"`
}
type SignedSelection struct {
	Selection Selection
	Signature NativeSignature `ssz-max:"65536"`
}

// DeliveryAuthorization is the winner's original signed Open, Selection and applicable RecoveryNotice.
type DeliveryAuthorization struct {
	Open     SignedOpen
	Selected SignedSelection
	Recovery DeliveryRecovery
}

func (s *Selection) SelectionID() (common.Hash, error) {
	root, err := HashTreeRoot(s)
	if err != nil {
		return common.Hash{}, err
	}
	return domainID("METIS_SELECTION_ID", root[:]), nil
}

func (b *Bid) BidID() (common.Hash, error) {
	root, err := HashTreeRoot(b)
	if err != nil {
		return common.Hash{}, err
	}
	return bidID(root), nil
}

func bidID(root common.Hash) common.Hash { return domainID("METIS_BID_ID", root[:]) }

// AuctionRecord carries the original validator signatures during an active auction.
type AuctionRecord struct {
	Record
	Recovery           DeliveryRecovery
	OpenSignature      NativeSignature `ssz-max:"65536"`
	SelectionSignature NativeSignature `ssz-max:"65536"`
}

func (r *AuctionRecord) SignedSelection() SignedSelection {
	return SignedSelection{Selection: r.Selection, Signature: bytes.Clone(r.SelectionSignature)}
}

// DeliverySnapshot exposes only the signed selection and its authorization.
// Transport callbacks may retain or modify their arguments.
func (r *AuctionRecord) DeliverySnapshot() *AuctionRecord {
	return &AuctionRecord{
		Open: r.Open, Winner: r.Winner.Clone(), Selection: r.Selection,
		OpenSignature:      bytes.Clone(r.OpenSignature),
		SelectionSignature: bytes.Clone(r.SelectionSignature),
		Recovery:           r.Recovery.Clone(),
	}
}

// PublicAuction contains only objects authorized for publication at this stage.
// The signed parent identifies the previous plan input in the installed state.
type PublicAuction struct {
	Open               Open
	OpenSignature      NativeSignature `ssz-max:"65536"`
	Plan               []byte          `ssz-max:"1024"`
	Winner             *SignedBid      `ssz-type:"optional-list"`
	Selection          Selection
	SelectionSignature NativeSignature `ssz-max:"65536"`
	Recovery           DeliveryRecovery
}

// PublicAuction projects the signed record to its public snapshot.
func (r *AuctionRecord) PublicAuction(plan []byte) PublicAuction {
	a := PublicAuction{Open: r.Open, OpenSignature: bytes.Clone(r.OpenSignature), Plan: bytes.Clone(plan)}
	if r.Selection != (Selection{}) {
		a.Winner = new(r.Winner.Clone())
		a.Selection, a.SelectionSignature = r.Selection, bytes.Clone(r.SelectionSignature)
		a.Recovery = r.Recovery.Clone()
	}
	return a
}

func (a *PublicAuction) Identities() (auction, selection common.Hash, err error) {
	auction, err = a.Open.AuctionID()
	if err == nil && a.Winner != nil {
		selection, err = a.Selection.SelectionID()
	}
	return
}

func domainID(name string, data []byte) common.Hash {
	d := objectDomain(name)
	return crypto.Keccak256Hash(d[:], data)
}
func (o *Open) AuctionID() (common.Hash, error) {
	data, err := MarshalSSZ(o)
	if err != nil {
		return common.Hash{}, err
	}
	build := domainID("METIS_BUILD_CONTEXT", data)
	buf := append([]byte{}, o.NetworkInstanceID[:]...)
	buf = binary.LittleEndian.AppendUint64(buf, o.Height)
	buf = append(buf, o.Parent.BlockID[:]...)
	buf = binary.LittleEndian.AppendUint64(buf, o.Attempt)
	return domainID("METIS_AUCTION_ID", append(buf, build[:]...)), nil
}

const MaxRecordBytes = 12 << 20

func DecodeRecord(data []byte) (*Record, error) {
	if len(data) > MaxRecordBytes {
		return nil, errors.New("record exceeds development limit")
	}
	var r Record
	if err := UnmarshalSSZ(&r, data); err != nil {
		return nil, err
	}
	if len(r.SignerKeys) != r.SignatureCount() {
		return nil, errors.New("incorrect role key count")
	}
	wire, err := r.wire()
	if err != nil {
		return nil, err
	}
	if match, err := matchesSSZ(&wire, data); err != nil || !match {
		return nil, errors.New("noncanonical replay record")
	}
	return &r, nil
}

const FirstAttempt = 1

// ExecutionTime is shared by actual Opens and simulations. A prebuild
// can reach the next second but cannot jump over a clock gap.
func ExecutionTime(parentEL, openTime uint64) (uint64, error) {
	if parentEL == math.MaxUint64 || openTime == math.MaxUint64 {
		return 0, errors.New("execution time overflow")
	}
	t := max(parentEL+1, openTime)
	if t > openTime+1 {
		return 0, errors.New("execution time outside prebuild window")
	}
	return t, nil
}
