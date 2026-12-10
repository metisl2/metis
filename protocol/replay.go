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
	OriginalInput []byte `ssz-max:"1048576"`
	Body          ResultBody
	Header        ResultHeader
}

// EqualInputs compares canonical history bytes across storage and wire representations.
func (r *ReplayRecord) EqualInputs(other *ReplayRecord) (bool, error) {
	left, err := MarshalSSZ(r)
	if err != nil {
		return false, err
	}
	right, err := MarshalSSZ(other)
	if err != nil {
		return false, err
	}
	return bytes.Equal(left, right), nil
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
