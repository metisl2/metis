package protocol

import (
	dynssz "github.com/pk910/dynamic-ssz"
)

const KeyRevealFaultEvidenceSelector = 1

type DecisionEvidence = dynssz.Union[struct {
	None  dynssz.None
	Fault KeyRevealFaultLocator
}]

type AuctionDecision struct {
	Predicate           uint8
	DecisionWindowStart uint64
	Evidence            DecisionEvidence
}

func (b *AuctionDecision) InvalidPayloadPredicate() bool {
	switch b.Predicate {
	case InvalidCandidateSSZPredicate, InvalidExecutionHashPredicate, InvalidKeyRevealPredicate, InvalidTransactionCountPredicate, InvalidExecutionBlockSizePredicate, InvalidTransactionPredicate:
		return true
	}
	return false
}

func (b *AuctionDecision) KeyRevealFault() (*KeyRevealFaultLocator, error) {
	switch data := b.Evidence.Data.(type) {
	case KeyRevealFaultLocator:
		if b.Evidence.Variant == KeyRevealFaultEvidenceSelector && b.Predicate == InvalidKeyRevealPredicate && data.Valid() {
			return &data, nil
		}
	case nil, dynssz.None:
		if b.Evidence.Variant == 0 && b.Predicate != InvalidKeyRevealPredicate {
			return nil, nil
		}
	}
	return nil, ErrKeyRevealFaultLocator
}

// Equal compares fields without validating the decision. Unknown evidence
// types never compare equal.
func (b AuctionDecision) Equal(other AuctionDecision) bool {
	// Interface equality only compares payloads when their types match.
	switch b.Evidence.Data.(type) {
	case nil, dynssz.None, KeyRevealFaultLocator:
		return b == other
	default:
		return false
	}
}

type resultBodyFields AuctionDecision

func (b AuctionDecision) MarshalSSZ() ([]byte, error) {
	if _, err := b.KeyRevealFault(); err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ((*resultBodyFields)(&b))
}

func (b AuctionDecision) HashTreeRoot() ([32]byte, error) {
	if _, err := b.KeyRevealFault(); err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot((*resultBodyFields)(&b))
}

func (b *AuctionDecision) UnmarshalSSZ(input []byte) error {
	var fields resultBodyFields
	if err := sszCodec.UnmarshalSSZ(&fields, input); err != nil {
		return err
	}
	next := AuctionDecision(fields)
	if _, err := next.KeyRevealFault(); err != nil {
		return err
	}
	*b = next
	return nil
}

func (b AuctionDecision) SizeSSZ() int {
	size, _ := sszCodec.SizeSSZ((*resultBodyFields)(&b))
	return size
}
