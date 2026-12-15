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

	// KeyRevealFault accepts explicit None, but canonical evidence uses nil.
	for _, input := range []*ReplayRecord{r, other} {
		fault, err := input.Body.KeyRevealFault()
		if err != nil || (fault == nil && input.Body.Evidence.Data != nil) || len(input.OriginalInput) > MaxCandidateBytes {
			return false
		}
	}

	// Evidence.Data is now either nil or a comparable KeyRevealFaultLocator.
	return r.Open == other.Open && r.Winner == other.Winner &&
		r.Selection == other.Selection && r.Header == other.Header &&
		r.Body == other.Body && bytes.Equal(r.OriginalInput, other.OriginalInput)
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

// HistoryEvidenceRange identifies the full range of an advertised proof or Accepted Batch.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
