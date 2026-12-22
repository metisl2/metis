package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// ReplayRecord contains the source inputs shared by Raw and Proven Replay.
type ReplayRecord struct {
	ResultBody    `ssz-type:"custom"`
	OriginalInput []byte `ssz-max:"8388608"`
	Header        ResultHeader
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
	return bytes.Equal(r.OriginalInput, other.OriginalInput)
}

type ReplayBid struct {
	Bid        Bid
	Descriptor ObjectDescriptor
}

func (r *Record) ReplayInputs() (ReplayRecord, error) {
	replay := ReplayRecord{OriginalInput: r.OriginalInput, Header: r.Header}
	winner := ReplayBid{r.Winner.Bid, r.Winner.Descriptor}
	if r.Validator != nil {
		if len(r.Winner.Signature) != 0 || r.Open != (Open{}) || winner != (ReplayBid{}) || r.Selection != (Selection{}) || !r.Decision.Equal(AuctionDecision{}) {
			return ReplayRecord{}, errProduction
		}
		replay.ResultBody = r.Validator.Body()
		return replay, nil
	}
	body, err := (AuctionBuild{r.Open, winner, r.Selection, r.Decision}).Body()
	if err != nil {
		return ReplayRecord{}, err
	}
	replay.ResultBody = body
	return replay, nil
}

// HistoryEvidenceRange covers one signature proof or a whole finalized settlement.
// ID is the proof artifact ID or the Accepted record's ordered BatchCommitment.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
