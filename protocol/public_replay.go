package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var ErrMissingCandidate = errors.New("native invalid candidate required")

// CheckInvalidExtent checks necessary length conditions only. State opens the
// entire candidate and checks the historical transaction limit and first fault.
func (d AuctionDecision) CheckInvalidExtent(length, limit, maxTransactions uint64, tail int) error {
	if length == 0 || length > limit || limit > MaxCandidateBytes || tail < 0 || tail%KeyRevealCommitmentBytes != 0 || tail > MaxKeyRevealsPerCandidate*KeyRevealCommitmentBytes {
		return errProduction
	}
	fault, err := d.KeyRevealFault()
	if err != nil {
		return err
	}
	minimum := uint64(8 + tail)
	switch d.Predicate {
	case InvalidCandidateSSZPredicate:
		if tail != 0 {
			return errProduction
		}
		minimum = 1
	case InvalidTransactionCountPredicate:
		if tail != 0 || maxTransactions >= MaxCandidateTransactions {
			return errProduction
		}
		minimum = 8 + 4*(maxTransactions+1)
	case InvalidKeyRevealPredicate:
		if tail != fault.WitnessCount()*KeyRevealCommitmentBytes {
			return ErrKeyRevealFaultLocator
		}
		minimum = 8 + (uint64(fault.Index)+1)*KeyRevealCommitmentBytes
	case InvalidTransactionPredicate:
		minimum += 4
	case InvalidExecutionHashPredicate, InvalidExecutionBlockSizePredicate:
	default:
		return errProduction
	}
	if length < minimum {
		return errProduction
	}
	return nil
}

// PublicReplay owns the V1 public tail selected by the committed result kind.
// Its zero value cannot be encoded or installed.
type PublicReplay struct {
	header          ResultHeader
	body            ResultBody
	tail            []byte
	hash            PublicRecordHash
	candidateLayout // For a penalty only the public commitments are retained.
}

func (p PublicReplay) Header() ResultHeader { return p.header }

func (p PublicReplay) Body() ResultBody { return p.body }

func (p PublicReplay) Kind() CommitResult { return CommitResult(p.header.Kind) }

func (p PublicReplay) RecordHash() PublicRecordHash { return p.hash }

func (p PublicReplay) AppendTail(dst []byte) []byte { return append(dst, p.tail...) }

func (p PublicReplay) TailLen() int { return len(p.tail) }

func (b ResultBody) equal(other ResultBody) bool {
	switch a := b.producer.(type) {
	case ValidatorBuild:
		v, ok := other.ValidatorBuild()
		return ok && a == v
	case AuctionBuild:
		v, ok := other.Auction()
		return ok && (a.Decision.Evidence.Variant != 0 || a.Decision.Evidence.Data == nil) && a.Open == v.Open && a.Winner == v.Winner && a.Selection == v.Selection && a.Decision.Equal(v.Decision)
	default:
		return false
	}
}

func (p PublicReplay) Equal(other PublicReplay) bool {
	return len(p.tail) <= MaxCandidateBytes && p.header == other.header && p.body.equal(other.body) && bytes.Equal(p.tail, other.tail)
}

func (p PublicReplay) CheckIdentity(height uint64) error {
	c, h := p.body.BuildContext(), p.header
	if height == 0 || h.Height != height || c.Height != height || c.Parent.H != height-1 ||
		h.NetworkInstanceID != c.NetworkInstanceID || h.ParentID != c.Parent.BlockID || h.ExecutionTime != c.ExecutionTime {
		return errors.New("replay identity differs from height or build context")
	}
	return nil
}

// Publication derives History separately from AuthList. CL-only results
// authenticate the plan but leave Published unchanged.
func (p PublicReplay) Publication(parent common.Hash) (bool, common.Hash) {
	plan := p.body.BuildContext().PublicationPlan
	if p.Kind() == Normal {
		return plan != parent, plan
	}
	return plan != parent, parent
}

func (r *Record) PublicReplay() (PublicReplay, error) {
	body, err := r.Body()
	if err != nil {
		return PublicReplay{}, err
	}
	f, err := projectNative(r.Header, body, r.OriginalInput, nil)
	if err != nil {
		return PublicReplay{}, err
	}
	p := f.Public()
	if p.Kind() == Normal {
		p.tail = bytes.Clone(p.tail)
	}
	return p, nil
}

func DecodePublicReplay(raw []byte) (PublicReplay, error) {
	h, b, tail, err := decodeReplayWire(raw)
	if err != nil {
		return PublicReplay{}, err
	}
	p := PublicReplay{header: h, body: b, tail: tail}
	if _, err = b.checkPayload(p.Kind(), CandidateBytes{raw: tail}, p.Kind() == InvalidPayload); err != nil {
		return PublicReplay{}, err
	}
	if err = p.complete(raw); err != nil {
		return PublicReplay{}, err
	}
	return p, nil
}

func (p *PublicReplay) complete(canonical []byte) error {
	root, err := p.body.BodyRoot()
	if err != nil {
		return err
	}
	if root != p.header.BodyRoot {
		return errors.New("record differs from committed body")
	}
	if p.reveals, err = p.checkedTail(); err != nil {
		return err
	}
	return p.bind(canonical)
}

func (p *PublicReplay) checkedTail() ([]KeyRevealCommitment, error) {
	if err := p.CheckIdentity(p.header.Height); err != nil {
		return nil, err
	}
	c := p.body.BuildContext()
	if c.MaxCandidateBytes < MinCandidateBytes || c.MaxCandidateBytes > MaxCandidateBytes {
		return nil, errProduction
	}
	d := p.body.Decision()
	switch p.Kind() {
	case InvalidPayload:
		if err := p.CheckInvalidProjection(MinTransactions); err != nil {
			return nil, err
		}
		if len(p.reveals) != 0 {
			return p.reveals, nil
		}
		var list []KeyRevealCommitment
		if len(p.tail) != 0 {
			if err := UnmarshalSSZ(&list, p.tail); err != nil {
				return nil, err
			}
		}
		return list, nil
	case Normal:
		if d.Predicate != 0 || len(p.tail) == 0 || uint64(len(p.tail)) > c.MaxCandidateBytes {
			return nil, errProduction
		}
		if p.end != 0 {
			return p.reveals, nil
		}
		layout, err := scanCandidate(p.tail)
		p.count, p.end = layout.count, layout.end
		return layout.reveals, err
	case NoReveal:
		if d.Predicate == 0 && len(p.tail) == 0 && !p.body.IsValidator() {
			return nil, nil
		}
	}
	return nil, errProduction
}

func (p PublicReplay) CheckInvalidProjection(maxTransactions uint64) error {
	a, ok := p.body.Auction()
	if !ok || p.Kind() != InvalidPayload {
		return errProduction
	}
	return a.Decision.CheckInvalidExtent(a.Winner.Descriptor.OriginalByteLength, a.Open.MaxCandidateBytes, maxTransactions, len(p.tail))
}

// ExpandedSize reserves the larger representation even without its opening.
func (p PublicReplay) ExpandedSize() int {
	n := p.SizeSSZ()
	if p.Kind() == InvalidPayload {
		a, _ := p.body.Auction()
		n += max(0, int(a.Winner.Descriptor.OriginalByteLength)-len(p.tail)) // #nosec G115 -- bounded by CheckInvalidExtent.
	}
	return n
}
