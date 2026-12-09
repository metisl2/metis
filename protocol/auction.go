package protocol

import (
	"bytes"
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type Head struct {
	H, E, Time                                           uint64
	BlockID, ConsensusRoot, ExecutionHash, ExecutionRoot common.Hash
}

type Open struct {
	ValidatorKeyID                                                                                 Hash
	Instance, ProtocolProfile, ExecutionProfile                                                    common.Hash
	Parent                                                                                         Head
	Height, Attempt, OpenTime, ExecutionTime, BidDeadline, SelectionDeadline, RevealWindow, Pacing uint64
	PublicationPlan, HeightContext                                                                 common.Hash
	MaxCandidateBytes                                                                              uint64
}

type Input struct {
	Coinbase common.Address
	Random   common.Hash
	BidGwei  uint64
	// Each element is an EIP-2718 signed transaction in canonical binary form.
	Transactions [][]byte              `ssz-max:"1024,1048576"`
	KeyReveals   []KeyRevealCommitment `ssz-max:"16"`
}

// CandidateDelivery carries canonical candidate bytes and detached PoP material.
// Only OriginalInput is described by the winning Bid.
type CandidateDelivery struct {
	OriginalInput      []byte             `ssz-max:"1048576"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

const MaxCandidateBytes = 1 << 20
const MaxCandidateDeliveryBytes = MaxCandidateBytes + 2*4 + MaxKeyRevealsPerCandidate*(4+MaxKeyRevealSidecarBytes)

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
type ResultBody struct {
	OpenRoot, SelectionRoot, Payload, ExecutionHash common.Hash
	DAGasPrice                                      uint64
	Predicate                                       uint8
	Recovery                                        DecisionRecovery
}
type ResultHeader struct {
	NetworkID                                        common.Hash
	Kind                                             uint8
	Height, Time                                     uint64
	ParentID, ConsensusRoot, ExecutionHash, BodyRoot common.Hash
}

// SignedHeader is the installed result announcement shared by range and gossip.
type SignedHeader struct {
	Header    ResultHeader
	Signature NativeSignature `ssz-max:"65536"`
}
type Record struct {
	Open               Open
	Winner             SignedBid
	Selection          Selection
	OriginalInput      []byte `ssz-max:"1048576"`
	Body               ResultBody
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
	Recovery DecisionRecovery
}

func (s *Selection) SelectionID() (common.Hash, error) {
	return auctionObjectID("METIS_SELECTION_ID", s)
}

func (b *Bid) BidID() (common.Hash, error) {
	return auctionObjectID("METIS_BID_ID", b)
}

// Both objects include AuctionID, which binds the network, profile, parent and attempt.
func auctionObjectID[T Bid | Selection](domain string, object *T) (common.Hash, error) {
	root, err := HashTreeRoot(object)
	if err != nil {
		return common.Hash{}, err
	}
	return domainID(domain, root[:]), nil
}

// AuctionRecord carries the original validator signatures during an active auction.
type AuctionRecord struct {
	Record
	OpenSignature      NativeSignature `ssz-max:"65536"`
	SelectionSignature NativeSignature `ssz-max:"65536"`
}

func (r *AuctionRecord) SignedSelection() SignedSelection {
	return SignedSelection{Selection: r.Selection, Signature: r.SelectionSignature}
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
	Recovery           DecisionRecovery
}

// PublicAuction projects the signed record to its public snapshot.
func (r *AuctionRecord) PublicAuction(plan []byte) PublicAuction {
	a := PublicAuction{Open: r.Open, OpenSignature: r.OpenSignature, Plan: plan}
	if r.Selection != (Selection{}) {
		a.Selection, a.SelectionSignature, a.Recovery = r.Selection, r.SelectionSignature, r.Body.Recovery
		a.Recovery.KeyRevealFault = nil
		winner := r.Winner
		a.Winner = &winner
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
	buf := append([]byte{}, o.Instance[:]...)
	buf = binary.LittleEndian.AppendUint64(buf, o.Height)
	buf = append(buf, o.Parent.BlockID[:]...)
	buf = binary.LittleEndian.AppendUint64(buf, o.Attempt)
	return domainID("METIS_AUCTION_ID", append(buf, build[:]...)), nil
}

const MaxRecordBytes = 2 << 20

func DecodeRecord(data []byte) (*Record, error) {
	if len(data) > MaxRecordBytes {
		return nil, errors.New("record exceeds development limit")
	}
	var r Record
	if err := UnmarshalSSZ(&r, data); err != nil {
		return nil, err
	}
	canonical, err := MarshalSSZ(&r)
	if err != nil || !bytes.Equal(canonical, data) {
		return nil, errors.New("noncanonical replay record")
	}
	return &r, nil
}

func HeightContext(parent Head, protocolProfile, executionProfile common.Hash) (common.Hash, error) {
	contextBytes, err := MarshalSSZ(&struct {
		Parent             Head
		Profile, Execution common.Hash
	}{parent, protocolProfile, executionProfile})
	if err != nil {
		return common.Hash{}, err
	}
	return domainID("METIS_HEIGHT_CONTEXT", contextBytes), nil
}

func RecoveryParametersID(lead, window uint64) Hash {
	params := binary.LittleEndian.AppendUint64(nil, lead)
	params = binary.LittleEndian.AppendUint64(params, window)
	return Hash(domainID("METIS_RECOVERY_PARAMETERS", params))
}

const FirstAttempt = 1
