package protocol

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"
	dynssz "github.com/pk910/dynamic-ssz"
)

// BuildContext freezes the authenticated inputs common to both producers.
// The Open interleaves the four extra auction fields in its own SSZ order.
type BuildContext struct {
	ValidatorKeyID                          Hash
	NetworkInstanceID                       common.Hash
	ProtocolVersion                         ProtocolVersion
	Parent                                  Head
	Height, OpenTime, ExecutionTime, Pacing uint64
	PublicationPlan                         common.Hash
	MaxCandidateBytes                       uint64
}

func (o Open) Context() BuildContext {
	return BuildContext{o.ValidatorKeyID, o.NetworkInstanceID, o.ProtocolVersion, o.Parent, o.Height, o.OpenTime, o.ExecutionTime, o.Pacing, o.PublicationPlan, o.MaxCandidateBytes}
}

type AuctionProduction struct {
	Attempt, BidDeadline, SelectionDeadline, RevealWindow uint64
	WinningBid                                            Bid
	Descriptor                                            ObjectDescriptor
	Selection                                             Selection
	DecisionWindowStart                                   uint64
	Predicate                                             uint8
	Evidence                                              DecisionEvidence
}

type ValidatorProduction struct{ Payload Hash }
type Production = dynssz.Union[struct {
	Auction   AuctionProduction
	Validator ValidatorProduction
}]

type ResultBody struct {
	Context    BuildContext
	Production Production
}

// ValidatorBuild carries no auction authorization, even for a zero-price Bid.
type ValidatorBuild struct {
	Context BuildContext
	Payload Hash
}

const (
	AuctionSelector   = 0
	ValidatorSelector = 1
)

var errProduction = errors.New("inconsistent production branch")

func productionContext(v *ValidatorBuild, o *Open) BuildContext {
	if v != nil {
		return v.Context
	}
	return o.Context()
}

func (r *Record) BuildContext() BuildContext { return productionContext(r.Validator, &r.Open) }

func (r *ReplayRecord) BuildContext() BuildContext { return productionContext(r.Validator, &r.Open) }

func (r *ReplayRecord) checkProduction() error {
	if r.Validator != nil {
		if r.Open != (Open{}) || r.Winner != (ReplayBid{}) || r.Selection != (Selection{}) || !r.Decision.Equal(AuctionDecision{}) {
			return errProduction
		}
		return nil
	}
	_, err := r.Decision.KeyRevealFault()
	return err
}

func (r *ReplayRecord) ResultBody() (ResultBody, error) {
	if err := r.checkProduction(); err != nil {
		return ResultBody{}, err
	}
	if r.Validator != nil {
		return ResultBody{r.Validator.Context, Production{Variant: ValidatorSelector, Data: ValidatorProduction{r.Validator.Payload}}}, nil
	}
	o := r.Open
	a := AuctionProduction{o.Attempt, o.BidDeadline, o.SelectionDeadline, o.RevealWindow, r.Winner.Bid, r.Winner.Descriptor, r.Selection, r.Decision.DecisionWindowStart, r.Decision.Predicate, r.Decision.Evidence}
	return ResultBody{o.Context(), Production{Variant: AuctionSelector, Data: a}}, nil
}

func (r *ReplayRecord) BodyRoot() (common.Hash, error) {
	b, err := r.ResultBody()
	if err != nil {
		return common.Hash{}, err
	}
	return HashTreeRoot(&b)
}

func (r *Record) BodyRoot() (common.Hash, error) {
	replay, err := r.ReplayInputs()
	if err != nil {
		return common.Hash{}, err
	}
	return replay.BodyRoot()
}

func (b BuildContext) ValidatorPayload(raw []byte) (Hash, error) {
	root, err := HashTreeRoot(&b)
	if err != nil {
		return Hash{}, err
	}
	return PayloadCommitment(Hash(root), DescribeObject(CandidateObject, NativeSSZ, raw), nil), nil
}

// CheckPayload authenticates the exact delivered bytes before any decoding,
// including malformed deliveries and candidates with no key reveals.
func (r *ReplayRecord) CheckPayload() (Hash, error) {
	if r.Validator != nil {
		if CommitResult(r.Header.Kind) != Normal || len(r.OriginalInput) == 0 || uint64(len(r.OriginalInput)) > r.Validator.Context.MaxCandidateBytes {
			return Hash{}, errProduction
		}
		p, err := r.Validator.Context.ValidatorPayload(r.OriginalInput)
		if err != nil || p != r.Validator.Payload {
			return Hash{}, errors.New("validator payload differs from build context")
		}
		return p, nil
	}
	d, b := r.Winner.Descriptor, r.Winner.Bid
	if d.ObjectType != CandidateObject || d.CodecVersion != NativeSSZ || d.OriginalByteLength == 0 || d.OriginalByteLength > r.Open.MaxCandidateBytes {
		return Hash{}, errors.New("invalid candidate descriptor")
	}
	if CommitResult(r.Header.Kind) == NoReveal {
		if len(r.OriginalInput) != 0 {
			return Hash{}, errors.New("unexpected delivery for NO_REVEAL")
		}
	} else if d != DescribeObject(CandidateObject, NativeSSZ, r.OriginalInput) {
		return Hash{}, errors.New("unattributable candidate")
	}
	id, err := r.Open.AuctionID()
	if err != nil || b.AuctionID != id || b.Payload != PayloadCommitment(Hash(id), d, nil) {
		return Hash{}, errors.New("invalid auction payload")
	}
	return b.Payload, nil
}

// The historical schema stores only the unsigned decision and detached
// witnesses. Live Open and Selection signatures stay in the signing journal.
type replaySSZ struct {
	Header        ResultHeader
	Body          ResultBody
	OriginalInput []byte `ssz-max:"8388608"`
}
type recordSSZ struct {
	Replay             replaySSZ
	Signatures         []NativeSignature  `ssz-max:"2,65536"`
	SignerKeys         []SigningKey       `ssz-max:"2"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

func (r *ReplayRecord) wire() (replaySSZ, error) {
	b, err := r.ResultBody()
	return replaySSZ{r.Header, b, r.OriginalInput}, err
}
func (w *replaySSZ) inputs() (ReplayRecord, error) {
	r := ReplayRecord{Header: w.Header, OriginalInput: w.OriginalInput}
	c := w.Body.Context
	switch data := w.Body.Production.Data.(type) {
	case AuctionProduction:
		r.Open = Open{c.ValidatorKeyID, c.NetworkInstanceID, c.ProtocolVersion, c.Parent, c.Height, data.Attempt, c.OpenTime, c.ExecutionTime, data.BidDeadline, data.SelectionDeadline, data.RevealWindow, c.Pacing, c.PublicationPlan, c.MaxCandidateBytes}
		r.Winner = ReplayBid{data.WinningBid, data.Descriptor}
		r.Selection = data.Selection
		r.Decision = AuctionDecision{Predicate: data.Predicate, DecisionWindowStart: data.DecisionWindowStart, Evidence: data.Evidence}
		if _, err := r.Decision.KeyRevealFault(); err != nil {
			return ReplayRecord{}, err
		}
	case ValidatorProduction:
		r.Validator = &ValidatorBuild{c, data.Payload}
	default:
		return ReplayRecord{}, errProduction
	}
	return r, nil
}
func (r *Record) wire() (recordSSZ, error) {
	replay, err := r.ReplayInputs()
	if err != nil {
		return recordSSZ{}, err
	}
	w, err := replay.wire()
	return recordSSZ{w, r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses}, err
}
func (r *ReplayRecord) UnmarshalSSZ(raw []byte) error {
	var wire replaySSZ
	if err := sszCodec.UnmarshalSSZ(&wire, raw); err != nil {
		return err
	}
	next, err := wire.inputs()
	if err != nil {
		return err
	}
	*r = next
	return nil
}
func (r *Record) UnmarshalSSZ(raw []byte) error {
	var wire recordSSZ
	if err := sszCodec.UnmarshalSSZ(&wire, raw); err != nil {
		return err
	}
	replay, err := wire.Replay.inputs()
	if err != nil {
		return err
	}
	if len(wire.Signatures) != replay.SignatureCount() {
		return errors.New("incorrect role signature count")
	}
	*r = Record{Validator: replay.Validator, Open: replay.Open, Selection: replay.Selection, Header: replay.Header, Decision: replay.Decision, OriginalInput: replay.OriginalInput, SignerKeys: wire.SignerKeys, KeyRevealWitnesses: wire.KeyRevealWitnesses, Signature: wire.Signatures[len(wire.Signatures)-1]}
	if replay.Validator == nil {
		r.Winner = SignedBid{replay.Winner.Bid, wire.Signatures[0], replay.Winner.Descriptor}
	}
	return nil
}
func (r ReplayRecord) MarshalSSZ() ([]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&wire)
}
func (r ReplayRecord) SizeSSZ() int {
	wire, err := r.wire()
	if err != nil {
		return 0
	}
	size, _ := sszCodec.SizeSSZ(&wire)
	return size
}
func (r ReplayRecord) HashTreeRoot() ([32]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot(&wire)
}
func (r Record) MarshalSSZ() ([]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&wire)
}
func (r Record) SizeSSZ() int {
	wire, err := r.wire()
	if err != nil {
		return 0
	}
	size, _ := sszCodec.SizeSSZ(&wire)
	return size
}
func (r Record) HashTreeRoot() ([32]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot(&wire)
}

func (b *ResultBody) UnmarshalSSZ(raw []byte) error {
	type bodyFields ResultBody
	var fields bodyFields
	if err := sszCodec.UnmarshalSSZ(&fields, raw); err != nil {
		return err
	}
	if a, ok := fields.Production.Data.(AuctionProduction); ok {
		if _, err := (&AuctionDecision{Predicate: a.Predicate, Evidence: a.Evidence}).KeyRevealFault(); err != nil {
			return err
		}
	}
	*b = ResultBody(fields)
	return nil
}
