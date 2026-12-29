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
type productionSSZ = dynssz.Union[struct {
	Auction   AuctionProduction
	Validator ValidatorProduction
}]

type resultBodySSZ struct {
	Context    BuildContext
	Production productionSSZ
}

// ResultBody holds one unsigned production. The SSZ union never reaches
// execution and a validator build cannot carry a stray auction field.
type ResultBody struct{ producer production }

type production interface{ buildContext() BuildContext }

type AuctionBuild struct {
	Open      Open
	Winner    ReplayBid
	Selection Selection
	Decision  AuctionDecision
}

func (a AuctionBuild) buildContext() BuildContext { return a.Open.Context() }

func (v ValidatorBuild) buildContext() BuildContext { return v.Context }

func (b ResultBody) BuildContext() BuildContext {
	if b.producer == nil {
		return BuildContext{}
	}
	return b.producer.buildContext()
}

func (b ResultBody) Auction() (AuctionBuild, bool) {
	a, ok := b.producer.(AuctionBuild)
	return a, ok
}

func (b ResultBody) ValidatorBuild() (ValidatorBuild, bool) {
	v, ok := b.producer.(ValidatorBuild)
	return v, ok
}

func (b ResultBody) IsValidator() bool {
	_, ok := b.producer.(ValidatorBuild)
	return ok
}

func (b ResultBody) Attempt() uint64 {
	a, _ := b.Auction()
	return a.Open.Attempt
}

func (b ResultBody) Decision() AuctionDecision {
	a, _ := b.Auction()
	return a.Decision
}

func (v ValidatorBuild) Body() ResultBody { return ResultBody{v} }

func (a AuctionBuild) Body() (ResultBody, error) {
	if _, err := a.Decision.KeyRevealFault(); err != nil {
		return ResultBody{}, err
	}
	return ResultBody{a}, nil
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

func (b ResultBody) wire() (resultBodySSZ, error) {
	switch p := b.producer.(type) {
	case ValidatorBuild:
		return resultBodySSZ{p.Context, productionSSZ{Variant: ValidatorSelector, Data: ValidatorProduction{p.Payload}}}, nil
	case AuctionBuild:
		o := p.Open
		a := AuctionProduction{o.Attempt, o.BidDeadline, o.SelectionDeadline, o.RevealWindow, p.Winner.Bid, p.Winner.Descriptor, p.Selection, p.Decision.DecisionWindowStart, p.Decision.Predicate, p.Decision.Evidence}
		return resultBodySSZ{o.Context(), productionSSZ{Variant: AuctionSelector, Data: a}}, nil
	default:
		return resultBodySSZ{}, errProduction
	}
}

func (b ResultBody) BodyRoot() (common.Hash, error) { return b.HashTreeRoot() }

func (r *Record) BodyRoot() (common.Hash, error) {
	body, err := r.Body()
	if err != nil {
		return common.Hash{}, err
	}
	return body.BodyRoot()
}

func (b BuildContext) ValidatorPayload(raw []byte) (Hash, error) {
	return b.validatorPayload(DescribeObject(CandidateObject, NativeSSZ, raw))
}

// TakeValidatorPayload binds the newly encoded local draft to the same
// bytes that will be sealed. The caller transfers ownership on success.
func (b BuildContext) TakeValidatorPayload(raw []byte) (CandidateBytes, Hash, error) {
	if len(raw) == 0 || len(raw) > MaxCandidateBytes || uint64(len(raw)) > b.MaxCandidateBytes {
		return CandidateBytes{}, Hash{}, errProduction
	}
	data := CandidateBytes{raw: raw, descriptor: DescribeObject(CandidateObject, NativeSSZ, raw)}
	payload, err := b.validatorPayload(data.descriptor)
	if err != nil {
		return CandidateBytes{}, Hash{}, err
	}
	return data, payload, nil
}

func (b BuildContext) validatorPayload(d ObjectDescriptor) (Hash, error) {
	root, err := HashTreeRoot(&b)
	if err != nil {
		return Hash{}, err
	}
	return PayloadCommitment(Hash(root), d, nil), nil
}

// CheckPayload checks a live delivery without constructing retained history.
func (r *Record) CheckPayload() (Hash, error) {
	body, err := r.Body()
	if err != nil {
		return Hash{}, err
	}
	return body.checkPayload(CommitResult(r.Header.Kind), CandidateBytes{raw: r.OriginalInput}, false)
}

func (body ResultBody) checkPayload(kind CommitResult, input CandidateBytes, public bool) (Hash, error) {
	original := input.raw
	if v, ok := body.ValidatorBuild(); ok {
		if kind != Normal || len(original) == 0 || uint64(len(original)) > v.Context.MaxCandidateBytes {
			return Hash{}, errProduction
		}
		p, err := v.Context.validatorPayload(input.describe())
		if err != nil || p != v.Payload {
			return Hash{}, errors.New("validator payload differs from build context")
		}
		return p, nil
	}
	a, ok := body.Auction()
	if !ok {
		return Hash{}, errProduction
	}
	d, b := a.Winner.Descriptor, a.Winner.Bid
	if d.ObjectType != CandidateObject || d.CodecVersion != NativeSSZ || d.OriginalByteLength == 0 || d.OriginalByteLength > a.Open.MaxCandidateBytes {
		return Hash{}, errors.New("invalid candidate descriptor")
	}
	if kind == NoReveal {
		if len(original) != 0 {
			return Hash{}, errors.New("unexpected delivery for NO_REVEAL")
		}
	} else if !public && d != input.describe() {
		return Hash{}, errors.New("unattributable candidate")
	}
	id, err := a.Open.AuctionID()
	if err != nil || b.AuctionID != id || b.Payload != PayloadCommitment(Hash(id), d, nil) {
		return Hash{}, errors.New("invalid auction payload")
	}
	return b.Payload, nil
}

// ReconstructPublicReplay derives the omitted commitments from retained fields.
// Signed and complete unsigned sources instead check their existing commitments.
func ReconstructPublicReplay(header ResultHeader, body ResultBody, input []byte) (PublicReplay, ReplayObligations, error) {
	var r PublicReplay
	var auth ReplayObligations
	var bidRoot, winner common.Hash
	var payload Hash
	var err error
	c := body.BuildContext()
	if CommitResult(header.Kind) != InvalidPayload && (CommitResult(header.Kind) == NoReveal) != (len(input) == 0) || uint64(len(input)) > c.MaxCandidateBytes {
		return r, auth, errProduction
	}
	if a, ok := body.Auction(); ok {
		d := a.Winner.Descriptor
		if CommitResult(header.Kind) == Normal {
			d = DescribeObject(CandidateObject, NativeSSZ, input)
		} else if d.ObjectType != CandidateObject || d.CodecVersion != NativeSSZ || d.OriginalByteLength == 0 || d.OriginalByteLength > c.MaxCandidateBytes {
			return r, auth, errProduction
		}
		a.Winner.Descriptor = d
		b := &a.Winner.Bid
		b.AuctionID, err = a.Open.AuctionID()
		if err != nil {
			return r, auth, err
		}
		payload = PayloadCommitment(Hash(b.AuctionID), d, nil)
		b.Payload = payload
		a.Selection, bidRoot, err = a.Open.selectBid(b, a.Selection.SignedTime)
		if err != nil {
			return r, auth, err
		}
		winner = a.Selection.WinningBid
		body = ResultBody{a}
	} else if body.IsValidator() && CommitResult(header.Kind) == Normal {
		payload, err = c.ValidatorPayload(input)
		if err != nil {
			return r, auth, err
		}
		body = ValidatorBuild{Context: c, Payload: payload}.Body()
	} else {
		return r, auth, errProduction
	}
	header.BodyRoot, err = body.BodyRoot()
	if err != nil {
		return r, auth, err
	}
	r = PublicReplay{header: header, body: body, tail: append([]byte(nil), input...)}
	r.reveals, err = r.checkedTail()
	if err != nil {
		return PublicReplay{}, auth, err
	}
	if err = r.bind(nil); err != nil {
		return PublicReplay{}, auth, err
	}
	auth.roles, err = r.roleStatements(bidRoot, winner)
	if err != nil {
		return PublicReplay{}, auth, err
	}
	auth.reveals, err = r.revealStatements(payload)
	return r, auth, err
}

// The historical schema stores only the unsigned decision and detached
// witnesses. Live Open and Selection signatures stay in the signing journal.
type replaySSZ struct {
	Header        ResultHeader
	Body          resultBodySSZ
	OriginalInput []byte `ssz-max:"8388608"`
}
type recordSSZ struct {
	Replay             replaySSZ
	Signatures         []NativeSignature  `ssz-max:"2,65536"`
	SignerKeys         []SigningKey       `ssz-max:"2"`
	KeyRevealWitnesses []KeyRevealSidecar `ssz-max:"16"`
}

func (p PublicReplay) wire(tail []byte) (replaySSZ, error) {
	body, err := p.body.wire()
	return replaySSZ{p.header, body, tail}, err
}

// The locked SSZ decoder allocates its byte lists. No part of the decoded
// record borrows the caller's input buffer.
func decodeReplayWire(raw []byte) (ResultHeader, ResultBody, []byte, error) {
	var wire replaySSZ
	if len(raw) == 0 || len(raw) > MaxRecordBytes {
		return ResultHeader{}, ResultBody{}, nil, errors.New("invalid replay record length")
	}
	if err := sszCodec.UnmarshalSSZ(&wire, raw); err != nil {
		return ResultHeader{}, ResultBody{}, nil, err
	}
	match, err := matchesSSZ(&wire, raw)
	if err != nil {
		return ResultHeader{}, ResultBody{}, nil, err
	}
	if !match {
		return ResultHeader{}, ResultBody{}, nil, errors.New("noncanonical replay")
	}
	body, err := wire.Body.decode()
	return wire.Header, body, wire.OriginalInput, err
}

func (w *resultBodySSZ) decode() (ResultBody, error) {
	c := w.Context
	switch data := w.Production.Data.(type) {
	case AuctionProduction:
		a := AuctionBuild{
			Open:      Open{c.ValidatorKeyID, c.NetworkInstanceID, c.ProtocolVersion, c.Parent, c.Height, data.Attempt, c.OpenTime, c.ExecutionTime, data.BidDeadline, data.SelectionDeadline, data.RevealWindow, c.Pacing, c.PublicationPlan, c.MaxCandidateBytes},
			Winner:    ReplayBid{data.WinningBid, data.Descriptor},
			Selection: data.Selection,
			Decision:  AuctionDecision{Predicate: data.Predicate, DecisionWindowStart: data.DecisionWindowStart, Evidence: data.Evidence},
		}
		return a.Body()
	case ValidatorProduction:
		return ValidatorBuild{c, data.Payload}.Body(), nil
	default:
		return ResultBody{}, errProduction
	}
}

func (r *Record) wire() (recordSSZ, error) {
	body, err := r.Body()
	if err != nil {
		return recordSSZ{}, err
	}
	b, err := body.wire()
	return recordSSZ{replaySSZ{r.Header, b, r.OriginalInput}, r.RawSignatures(), r.SignerKeys, r.KeyRevealWitnesses}, err
}

func (r *Record) UnmarshalSSZ(raw []byte) error {
	var wire recordSSZ
	if err := sszCodec.UnmarshalSSZ(&wire, raw); err != nil {
		return err
	}
	body, err := wire.Replay.Body.decode()
	if err != nil {
		return err
	}
	if len(wire.Signatures) != body.SignatureCount() {
		return errors.New("incorrect role signature count")
	}
	*r = body.signed(wire.Replay.Header, wire.Replay.OriginalInput, wire.Signatures, wire.SignerKeys, wire.KeyRevealWitnesses)
	return nil
}

func (p PublicReplay) marshal(tail []byte) ([]byte, error) {
	wire, err := p.wire(tail)
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&wire)
}

func (p PublicReplay) MarshalSSZ() ([]byte, error) { return p.marshal(p.tail) }

func (f NativeReplay) MarshalSSZ() ([]byte, error) { return f.public.marshal(f.original()) }

func (p PublicReplay) SizeSSZ() int {
	wire, err := p.wire(p.tail)
	if err != nil {
		return 0
	}
	n, _ := sszCodec.SizeSSZ(&wire)
	return n
}

func (f NativeReplay) SizeSSZ() int {
	return f.public.SizeSSZ() - len(f.public.tail) + len(f.original())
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

func (r ResultBody) MarshalSSZ() ([]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&wire)
}

func (r ResultBody) SizeSSZ() int {
	wire, err := r.wire()
	if err != nil {
		return 0
	}
	size, _ := sszCodec.SizeSSZ(&wire)
	return size
}

func (r ResultBody) HashTreeRoot() ([32]byte, error) {
	wire, err := r.wire()
	if err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot(&wire)
}

func (b *ResultBody) UnmarshalSSZ(raw []byte) error {
	var wire resultBodySSZ
	if err := sszCodec.UnmarshalSSZ(&wire, raw); err != nil {
		return err
	}
	body, err := wire.decode()
	if err == nil {
		*b = body
	}
	return err
}

// ReplayPrefixSize returns the unsigned container size before its variable tail.
func (b ResultBody) ReplayPrefixSize() int {
	return PublicReplay{body: b}.SizeSSZ()
}
