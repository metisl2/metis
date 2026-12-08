package protocol

import (
	"github.com/ethereum/go-ethereum/common"
	dynssz "github.com/pk910/dynamic-ssz"
)

// ReplayRecord contains the source inputs shared by Raw and Proven Replay.
type ReplayRecord struct {
	Open          Open
	Winner        ReplayBid
	Selection     Selection
	OriginalInput []byte `ssz-max:"1048576"`
	Body          UnsignedResultBody
	Header        ResultHeader
}

type ReplayBid struct {
	Bid        Bid
	Descriptor ObjectDescriptor
}

type UnsignedResultBody struct {
	OpenRoot, SelectionRoot, Payload, ExecutionHash common.Hash
	DAGasPrice                                      uint64
	Predicate                                       uint8
	DecisionRecoveryRound                           uint64
	ActualRecoveryNotice                            dynssz.Union[struct {
		None   dynssz.None
		Notice RecoveryNotice
	}]
}

func (b *ResultBody) Unsigned() (UnsignedResultBody, error) {
	if err := b.Recovery.validate(); err != nil {
		return UnsignedResultBody{}, err
	}
	body := UnsignedResultBody{
		OpenRoot: b.OpenRoot, SelectionRoot: b.SelectionRoot,
		Payload: b.Payload, ExecutionHash: b.ExecutionHash, DAGasPrice: b.DAGasPrice,
		Predicate: b.Predicate, DecisionRecoveryRound: b.Recovery.DecisionRecoveryRound,
	}
	if notice := b.Recovery.ActualRecoveryNotice; notice != nil {
		body.ActualRecoveryNotice.Variant = 1
		body.ActualRecoveryNotice.Data = notice.Notice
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
