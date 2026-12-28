package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// ReplayRecord contains the source inputs shared by Raw and Proven Replay.
type ReplayRecord struct {
	invalidTail   []byte
	ResultBody    `ssz-type:"custom"`
	OriginalInput []byte `ssz-max:"8388608"`
	Header        ResultHeader
}

// CheckIdentity binds the duplicated fields of an unsigned record to its
// archive height. The caller authenticates the network and full parent Head.
func (r *ReplayRecord) CheckIdentity(height uint64) error {
	c, h := r.BuildContext(), r.Header
	if height == 0 || h.Height != height || c.Height != height || c.Parent.H != height-1 ||
		h.NetworkInstanceID != c.NetworkInstanceID || h.ParentID != c.Parent.BlockID || h.ExecutionTime != c.ExecutionTime {
		return errors.New("replay identity differs from height or build context")
	}
	return nil
}

// Publication derives the History obligation separately from AuthList.
// CL-only results authenticate the candidate but leave Published unchanged.
func (r *ReplayRecord) Publication(parent common.Hash) (update bool, published common.Hash) {
	plan := r.BuildContext().PublicationPlan
	published = parent
	if CommitResult(r.Header.Kind) == Normal {
		published = plan
	}
	return plan != parent, published
}

// EqualInputs compares canonical history bytes across storage and wire representations.
// A nil record equals only another nil record. Oversized inputs and
// noncanonical decision evidence never compare equal.
func (r *ReplayRecord) EqualInputs(other *ReplayRecord) bool {
	if r == nil || other == nil {
		return r == other
	}

	if len(r.OriginalInput) > MaxCandidateBytes || len(other.OriginalInput) > MaxCandidateBytes {
		return false
	}
	if r.Header != other.Header {
		return false
	}
	switch p := r.producer.(type) {
	case ValidatorBuild:
		if v, ok := other.ValidatorBuild(); !ok || p != v {
			return false
		}
	case AuctionBuild:
		a, ok := other.Auction()
		if !ok || a.Open != p.Open || a.Winner != p.Winner || a.Selection != p.Selection || !a.Decision.Equal(p.Decision) {
			return false
		}
		fault, err := p.Decision.KeyRevealFault()
		if err != nil || (fault == nil && p.Decision.Evidence.Data != nil) {
			return false
		}
	default:
		return false
	}
	return r.PublicOnly() == other.PublicOnly() && bytes.Equal(r.invalidTail, other.invalidTail) && bytes.Equal(r.OriginalInput, other.OriginalInput)
}

type ReplayBid struct {
	Bid        Bid
	Descriptor ObjectDescriptor
}

// Body checks the production branch without requiring a decided result.
// Live rounds and signed evidence must remain usable before replay validation.
func (r *Record) Body() (ResultBody, error) {
	winner := ReplayBid{r.Winner.Bid, r.Winner.Descriptor}
	if r.Validator != nil {
		if len(r.Winner.Signature) != 0 || r.Open != (Open{}) || winner != (ReplayBid{}) || r.Selection != (Selection{}) || !r.Decision.Equal(AuctionDecision{}) {
			return ResultBody{}, errProduction
		}
		return r.Validator.Body(), nil
	}
	return (AuctionBuild{r.Open, winner, r.Selection, r.Decision}).Body()
}

func (r *Record) ReplayInputs() (ReplayRecord, error) {
	body, err := r.Body()
	if err != nil {
		return ReplayRecord{}, err
	}
	return ReplayRecord{ResultBody: body, OriginalInput: r.OriginalInput, Header: r.Header}, nil
}

// HistoryEvidenceRange covers one signature proof or a whole finalized settlement.
// ID is the proof artifact ID or the Accepted record's ordered BatchCommitment.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
