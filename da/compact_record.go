package da

import (
	"encoding/binary"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

const (
	tagKindBits      = 2
	tagKindMask      = (1 << tagKindBits) - 1
	tagNormal        = byte(protocol.Normal)
	tagMissing       = byte(protocol.NoReveal)
	tagInvalid       = byte(protocol.InvalidPayload)
	tagValidator     = protocol.ValidatorSelector<<tagKindBits | tagNormal
	commonSuffix     = 2*common.HashLength + 8 // PublicationPlan, MaxCandidateBytes, ConsensusRoot
	commonPrefix     = 1 + common.HashLength + 2*8 + commonSuffix
	firstParent      = 4*common.HashLength + 3*8
	bidFields        = 3*8 + 2*common.HashLength // Attempt, SequencerIndex, Amount and the two Bid hashes
	auctionFields    = bidFields + 3*8
	validatorFields  = common.HashLength + 8
	descriptorFields = 8 + common.HashLength
)

// A zero predecessor denotes a Segment start. A Blob boundary has no effect.
func prefixBase(previous protocol.CommitResult) int {
	switch previous {
	case 0:
		return commonPrefix + firstParent + common.HashLength
	case protocol.Normal:
		return commonPrefix + common.HashLength
	default:
		return commonPrefix
	}
}

var (
	auctionOffset = func() protocol.ResultBody {
		b, err := (protocol.AuctionBuild{}).Body()
		if err != nil {
			panic(err)
		}
		return b
	}().ReplayPrefixSize()
	validatorOffset = protocol.ValidatorBuild{}.Body().ReplayPrefixSize()
	errCompact      = errors.New("invalid compact record")
)

// Inspect bounded fields before hashing or allocating. The returned size
// reserves the complete native record, including an omitted candidate.
func compactExtent(raw []byte, previous protocol.CommitResult) (prefix, canonical int, err error) {
	base := prefixBase(previous)
	if len(raw) < base {
		return 0, 0, errCompact
	}
	limit := binary.LittleEndian.Uint64(raw[base-commonSuffix+common.HashLength:])
	if limit < protocol.MinCandidateBytes || limit > protocol.MaxCandidateBytes {
		return 0, 0, errCompact
	}

	offset := auctionOffset
	switch raw[0] {
	case tagNormal:
		prefix = base + auctionFields
	case tagValidator:
		prefix = base + validatorFields
		offset = validatorOffset
	case tagMissing, tagInvalid:
		prefix = base + auctionFields + descriptorFields
		if len(raw) < prefix {
			return 0, 0, errCompact
		}
		original := binary.LittleEndian.Uint64(raw[base+bidFields:])
		if raw[0] == tagMissing {
			if len(raw) != prefix || original == 0 || original > limit {
				return 0, 0, errCompact
			}
			return prefix, offset, nil
		}
		if len(raw) == prefix {
			return 0, 0, errCompact
		}
		d := protocol.AuctionDecision{Predicate: raw[prefix]}
		prefix++
		if d.Predicate == protocol.InvalidKeyRevealPredicate {
			if len(raw) < prefix+2 {
				return 0, 0, errCompact
			}
			locator := protocol.KeyRevealFaultLocator{Index: raw[prefix], Stage: protocol.KeyRevealFaultStage(raw[prefix+1])}
			d.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector, Data: locator}
			prefix += 2
			offset += 2
		}
		tail := len(raw) - prefix
		if d.CheckInvalidExtent(original, limit, protocol.MinTransactions, tail) != nil {
			return 0, 0, errCompact
		}
		return prefix, offset + max(int(original), tail), nil // #nosec G115 -- CheckInvalidExtent bounds original by MaxCandidateBytes.
	default:
		return 0, 0, errCompact
	}
	tail := len(raw) - prefix
	if tail <= 0 || tail > protocol.MaxRecordBytes-offset || uint64(tail) > limit {
		return 0, 0, errCompact
	}
	return prefix, offset + tail, nil
}

// replayLink retains just the fields that constrain the next record.
// The EL state root after a NORMAL must come from the next parent opening.
type replayLink struct {
	parent  protocol.Head
	kind    protocol.CommitResult
	network common.Hash
}

func nextLink(r *protocol.PublicReplay, block common.Hash) (replayLink, error) {
	h := r.Header()
	c := r.Body().BuildContext()
	kind := protocol.CommitResult(h.Kind)
	e := c.Parent.E
	if kind == protocol.Normal {
		if e == math.MaxUint64 {
			return replayLink{}, protocol.ErrHeightOverflow
		}
		e++
	}
	return replayLink{protocol.Head{H: h.Height, E: e, Time: h.Time, BlockID: block, ConsensusRoot: h.ConsensusRoot,
		ExecutionHash: h.ExecutionHash, ExecutionRoot: c.Parent.ExecutionRoot}, kind, h.NetworkInstanceID}, nil
}

func (l replayLink) check(c protocol.BuildContext) error {
	if c.Height == 0 || c.Parent.H != c.Height-1 {
		return errors.New("invalid compact parent height")
	}
	if l.kind != 0 {
		if l.kind == protocol.Normal {
			l.parent.ExecutionRoot = c.Parent.ExecutionRoot
		}
		if l.network != c.NetworkInstanceID || l.parent != c.Parent {
			return errors.New("discontinuous compact parent")
		}
	}
	return nil
}

func checkDecision(a *protocol.AuctionBuild, h protocol.ResultHeader) error {
	deadline, err := protocol.DecisionDeadline(a.Open, a.Selection, a.Decision.DecisionWindowStart)
	if err != nil {
		return err
	}
	if h.Time < a.Decision.DecisionWindowStart || h.Kind == tagMissing && h.Time < deadline {
		return errors.New("premature auction result")
	}
	return nil
}

// Both compact writers check omitted fields before projecting the signed
// record. An inconsistent Open must be rejected before deriving its payload.
func compactSource(r *protocol.Record, previous replayLink) (protocol.PublicReplay, error) {
	body, err := r.Body()
	if err != nil {
		return protocol.PublicReplay{}, err
	}
	if err := checkCompactSource(r.Header, body, previous); err != nil {
		return protocol.PublicReplay{}, err
	}
	return r.PublicReplay()
}
func checkCompactSource(h protocol.ResultHeader, body protocol.ResultBody, previous replayLink) error {
	c := body.BuildContext()
	if err := previous.check(c); err != nil {
		return err
	}
	if c.Pacing != protocol.ResultPacingSeconds || c.MaxCandidateBytes < protocol.MinCandidateBytes || c.MaxCandidateBytes > protocol.MaxCandidateBytes {
		return errCompact
	}
	if a, ok := body.Auction(); ok {
		o, err := c.AuctionOpen(a.Open.Attempt)
		if err != nil || o != a.Open {
			return errors.New("inconsistent auction Open")
		}
		selected, err := o.SelectBid(&a.Winner.Bid, a.Selection.SignedTime)
		if err != nil || selected != a.Selection {
			return errors.New("inconsistent auction Selection")
		}
		execution := c.Parent.ExecutionHash
		if h.Kind == tagNormal {
			execution = a.Winner.Bid.ExecutionHash
		}
		if h.ExecutionHash != execution {
			return errors.New("inconsistent auction execution hash")
		}
		return checkDecision(&a, h)
	}
	if h.Kind != tagNormal || !body.IsValidator() {
		return errCompact
	}
	return nil
}

// appendCompact writes a checked source in its final Segment position.
func appendCompact(dst []byte, r *protocol.PublicReplay, previous protocol.CommitResult) []byte {
	c, h := r.Body().BuildContext(), r.Header()
	p := c.Parent
	tag := h.Kind
	if r.Body().IsValidator() {
		tag = tagValidator
	}
	dst = append(dst, tag)
	b := func(x [32]byte) { dst = append(dst, x[:]...) }
	u := func(x uint64) { dst = binary.LittleEndian.AppendUint64(dst, x) }
	if previous == 0 {
		b(h.NetworkInstanceID)
		u(h.Height)
		b(h.ParentID)
		u(p.E)
		u(p.Time)
		b(p.ConsensusRoot)
		b(p.ExecutionHash)
	}
	if previous == 0 || previous == protocol.Normal {
		b(p.ExecutionRoot)
	}
	b(c.ValidatorKeyID)
	u(c.OpenTime)
	u(c.ExecutionTime)
	b(c.PublicationPlan)
	u(c.MaxCandidateBytes)
	b(h.ConsensusRoot)
	if a, ok := r.Body().Auction(); ok {
		w := a.Winner
		u(a.Open.Attempt)
		u(w.Bid.SequencerIndex)
		u(w.Bid.Amount)
		b(w.Bid.SequencerKeyID)
		b(w.Bid.ExecutionHash)
		if tag == tagMissing || tag == tagInvalid {
			u(w.Descriptor.OriginalByteLength)
			b(w.Descriptor.OriginalBytesHash)
		}
		u(a.Selection.SignedTime)
		u(a.Decision.DecisionWindowStart)
		u(h.Time)
		if tag == tagInvalid {
			dst = append(dst, a.Decision.Predicate)
			if fault, _ := a.Decision.KeyRevealFault(); fault != nil {
				dst = append(dst, fault.Index, byte(fault.Stage))
			}
		}
	} else {
		b(h.ExecutionHash)
		u(h.Time)
	}
	return r.AppendTail(dst)
}

type restoredRecord struct {
	protocol.PublicReplay
	auth protocol.ReplayObligations
}

// The caller establishes prefix with compactExtent on this exact bounded
// record. Fixed-width reads below never consume any part of the next record.
func restoreCompact(raw []byte, prefix int, previous replayLink, schedule protocol.Schedule) (restoredRecord, error) {
	var r restoredRecord
	var body protocol.ResultBody
	tag := raw[0]
	data := raw[1:prefix]
	b := func() [32]byte { x := [32]byte(data); data = data[32:]; return x }
	u := func() uint64 { x := binary.LittleEndian.Uint64(data); data = data[8:]; return x }
	c := protocol.BuildContext{Parent: previous.parent, NetworkInstanceID: previous.network, Pacing: protocol.ResultPacingSeconds}
	p := &c.Parent
	if previous.kind == 0 {
		c.NetworkInstanceID = b()
		c.Height = u()
		if c.Height == 0 {
			return r, protocol.ErrHeightOverflow
		}
		p.H = c.Height - 1
		p.BlockID = b()
		p.E = u()
		p.Time = u()
		p.ConsensusRoot = b()
		p.ExecutionHash = b()
	} else {
		if p.H == math.MaxUint64 {
			return r, protocol.ErrHeightOverflow
		}
		c.Height = p.H + 1
	}
	if previous.kind == 0 || previous.kind == protocol.Normal {
		p.ExecutionRoot = b()
	}
	c.ValidatorKeyID = b()
	c.OpenTime = u()
	c.ExecutionTime = u()
	c.PublicationPlan = b()
	c.MaxCandidateBytes = u()
	tail := raw[prefix:]
	var err error
	c.ProtocolVersion, err = schedule.RequireVersion(c.ExecutionTime)
	if err != nil {
		return r, err
	}
	h := protocol.ResultHeader{Kind: tag & tagKindMask, NetworkInstanceID: c.NetworkInstanceID, Height: c.Height, ParentID: p.BlockID,
		ExecutionTime: c.ExecutionTime, ConsensusRoot: b(), ExecutionHash: p.ExecutionHash}
	if tag == tagValidator {
		h.ExecutionHash = b()
		h.Time = u()
		body = protocol.ValidatorBuild{Context: c}.Body()
	} else {
		o, err := c.AuctionOpen(u())
		if err != nil {
			return r, err
		}
		bid := protocol.Bid{SequencerIndex: u(), Amount: u(), SequencerKeyID: b(), ExecutionHash: b()}
		if tag == tagNormal {
			h.ExecutionHash = bid.ExecutionHash
		}
		var desc protocol.ObjectDescriptor
		if tag == tagMissing || tag == tagInvalid {
			desc = protocol.ObjectDescriptor{ObjectType: protocol.CandidateObject, CodecVersion: protocol.NativeSSZ, OriginalByteLength: u(), OriginalBytesHash: b()}
		}
		a := protocol.AuctionBuild{Open: o, Winner: protocol.ReplayBid{Bid: bid, Descriptor: desc}, Selection: protocol.Selection{SignedTime: u()}}
		a.Decision.DecisionWindowStart = u()
		h.Time = u()
		if tag == tagInvalid {
			a.Decision.Predicate = data[0]
			if a.Decision.Predicate == protocol.InvalidKeyRevealPredicate {
				a.Decision.Evidence = protocol.DecisionEvidence{Variant: protocol.KeyRevealFaultEvidenceSelector,
					Data: protocol.KeyRevealFaultLocator{Index: data[1], Stage: protocol.KeyRevealFaultStage(data[2])}}
			}
		}
		body, err = a.Body()
		if err != nil {
			return r, err
		}
	}
	if err := checkReplayTime(c, h); err != nil {
		return r, err
	}
	r.PublicReplay, r.auth, err = protocol.ReconstructPublicReplay(h, body, tail)
	if err == nil {
		if a, ok := r.Body().Auction(); ok {
			err = checkDecision(&a, h)
		}
	}
	return r, err
}
