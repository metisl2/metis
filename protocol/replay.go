package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// ReplayRecord contains the source inputs shared by Raw and Proven Replay.
type ReplayRecord struct {
	Open          Open
	Winner        ReplayBid
	Selection     Selection
	OriginalInput []byte `ssz-max:"8388608"`
	Body          ResultBody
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
	if r.Open != other.Open || r.Winner != other.Winner || r.Selection != other.Selection ||
		r.Header != other.Header || !r.Body.Equal(other.Body) {
		return false
	}
	// Identical bodies need only one canonicality check. SSZ encodes None as nil.
	fault, err := r.Body.KeyRevealFault()
	if err != nil || (fault == nil && r.Body.Evidence.Data != nil) {
		return false
	}
	return bytes.Equal(r.OriginalInput, other.OriginalInput)
}

type ReplayBid struct {
	Bid        Bid
	Descriptor ObjectDescriptor
}

func (r *Record) ReplayInputs() (ReplayRecord, error) {
	if _, err := r.Body.KeyRevealFault(); err != nil {
		return ReplayRecord{}, err
	}
	return ReplayRecord{
		Open:      r.Open,
		Winner:    ReplayBid{Bid: r.Winner.Bid, Descriptor: r.Winner.Descriptor},
		Selection: r.Selection, OriginalInput: r.OriginalInput, Body: r.Body, Header: r.Header,
	}, nil
}

// HistoryEvidenceRange covers one signature proof or a whole finalized settlement.
// ID is the proof artifact ID or the Accepted record's ordered BatchCommitment.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
