package protocol

import (
	"bytes"
	"errors"

	"github.com/ethereum/go-ethereum/common"
	dynssz "github.com/pk910/dynamic-ssz"
)

var ErrKeyRevealFaultLocator = errors.New("predicate 3 requires exactly one valid key reveal fault locator")

// ReplayRecord contains the source inputs shared by Raw and Proven Replay.
type ReplayRecord struct {
	Open          Open
	Winner        ReplayBid
	Selection     Selection
	OriginalInput []byte `ssz-max:"1048576"`
	Body          UnsignedResultBody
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

type noticeWithKeyRevealFault struct {
	Notice RecoveryNotice
	Fault  KeyRevealFaultLocator
}

type UnsignedResultBody struct {
	OpenRoot, SelectionRoot, Payload, ExecutionHash common.Hash
	Predicate                                       uint8
	DecisionRecoveryRound                           uint64
	DecisionEvidence                                dynssz.Union[struct {
		None        dynssz.None
		Notice      RecoveryNotice
		Fault       KeyRevealFaultLocator
		NoticeFault noticeWithKeyRevealFault
	}]
}

func (b *UnsignedResultBody) Evidence() (*RecoveryNotice, *KeyRevealFaultLocator, error) {
	var notice *RecoveryNotice
	var fault *KeyRevealFaultLocator
	var selector uint8
	switch data := b.DecisionEvidence.Data.(type) {
	case RecoveryNotice:
		notice, selector = &data, 1
	case KeyRevealFaultLocator:
		fault, selector = &data, 2
	case noticeWithKeyRevealFault:
		notice, fault, selector = &data.Notice, &data.Fault, 3
	}
	if b.DecisionEvidence.Variant != selector {
		return nil, nil, ErrDecisionRecovery
	}
	if (b.Predicate == InvalidKeyRevealPredicate) != (fault != nil) || fault != nil && !fault.Valid() {
		return nil, nil, ErrKeyRevealFaultLocator
	}
	if (b.DecisionRecoveryRound == 0) != (notice == nil) || notice != nil && notice.RecoveryRound != b.DecisionRecoveryRound {
		return nil, nil, ErrDecisionRecovery
	}
	return notice, fault, nil
}

func (b *ResultBody) Unsigned() (UnsignedResultBody, error) {
	if err := b.Recovery.validate(); err != nil {
		return UnsignedResultBody{}, err
	}
	body := UnsignedResultBody{
		OpenRoot: b.OpenRoot, SelectionRoot: b.SelectionRoot,
		Payload: b.Payload, ExecutionHash: b.ExecutionHash,
		Predicate: b.Predicate, DecisionRecoveryRound: b.Recovery.DecisionRecoveryRound,
	}
	notice, fault := b.Recovery.ActualRecoveryNotice, b.Recovery.KeyRevealFault
	if (b.Predicate == InvalidKeyRevealPredicate) != (fault != nil) {
		return UnsignedResultBody{}, ErrKeyRevealFaultLocator
	}
	switch {
	case notice != nil && fault != nil:
		body.DecisionEvidence.Variant = 3
		body.DecisionEvidence.Data = noticeWithKeyRevealFault{notice.Notice, *fault}
	case fault != nil:
		body.DecisionEvidence.Variant = 2
		body.DecisionEvidence.Data = *fault
	case notice != nil:
		body.DecisionEvidence.Variant = 1
		body.DecisionEvidence.Data = notice.Notice
	}
	return body, nil
}

func (b *ResultBody) BodyRoot() (common.Hash, error) {
	body, err := b.Unsigned()
	if err != nil {
		return common.Hash{}, err
	}
	return HashTreeRoot(&body)
}

func (r *Record) ReplayInputs() (ReplayRecord, error) {
	body, err := r.Body.Unsigned()
	if err != nil {
		return ReplayRecord{}, err
	}
	return ReplayRecord{
		Open:      r.Open,
		Winner:    ReplayBid{Bid: r.Winner.Bid, Descriptor: r.Winner.Descriptor},
		Selection: r.Selection, OriginalInput: r.OriginalInput, Body: body, Header: r.Header,
	}, nil
}

// HistoryEvidenceRange identifies the full range of an advertised proof or Accepted Batch.
type HistoryEvidenceRange struct {
	Start, End uint64
	ID         common.Hash
}
