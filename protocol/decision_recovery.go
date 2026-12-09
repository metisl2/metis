package protocol

import (
	"errors"

	dynssz "github.com/pk910/dynamic-ssz"
)

// DecisionRecovery carries the delivery window evidence and, for predicate 3,
// the fault locator committed by the final result.
type DecisionRecovery struct {
	DecisionRecoveryRound uint64
	ActualRecoveryNotice  *SignedRecoveryNotice
	KeyRevealFault        *KeyRevealFaultLocator
}

type signedNoticeWithKeyRevealFault struct {
	Notice SignedRecoveryNotice
	Fault  KeyRevealFaultLocator
}

type signedDecisionEvidence = dynssz.Union[struct {
	None        dynssz.None
	Notice      SignedRecoveryNotice
	Fault       KeyRevealFaultLocator
	NoticeFault signedNoticeWithKeyRevealFault
}]

type decisionRecoveryFields struct {
	DecisionRecoveryRound uint64
	Evidence              signedDecisionEvidence
}

var ErrDecisionRecovery = errors.New("round zero requires no notice; a positive round requires a notice of the same round")

func (d DecisionRecovery) validate() error {
	if d.KeyRevealFault != nil && !d.KeyRevealFault.Valid() {
		return errors.New("invalid key reveal fault locator")
	}
	if d.ActualRecoveryNotice == nil {
		if d.DecisionRecoveryRound == 0 {
			return nil
		}
	} else if d.DecisionRecoveryRound != 0 && d.ActualRecoveryNotice.Notice.RecoveryRound == d.DecisionRecoveryRound {
		return nil
	}
	return ErrDecisionRecovery
}

func (d DecisionRecovery) fields() (decisionRecoveryFields, error) {
	if err := d.validate(); err != nil {
		return decisionRecoveryFields{}, err
	}
	f := decisionRecoveryFields{DecisionRecoveryRound: d.DecisionRecoveryRound}
	switch {
	case d.ActualRecoveryNotice != nil && d.KeyRevealFault != nil:
		f.Evidence = signedDecisionEvidence{Variant: 3, Data: signedNoticeWithKeyRevealFault{*d.ActualRecoveryNotice, *d.KeyRevealFault}}
	case d.KeyRevealFault != nil:
		f.Evidence = signedDecisionEvidence{Variant: 2, Data: *d.KeyRevealFault}
	case d.ActualRecoveryNotice != nil:
		f.Evidence = signedDecisionEvidence{Variant: 1, Data: *d.ActualRecoveryNotice}
	}
	return f, nil
}

func (d DecisionRecovery) MarshalSSZ() ([]byte, error) {
	f, err := d.fields()
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&f)
}

func (d DecisionRecovery) HashTreeRoot() ([32]byte, error) {
	f, err := d.fields()
	if err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot(&f)
}

func (d *DecisionRecovery) UnmarshalSSZ(input []byte) error {
	var f decisionRecoveryFields
	if err := sszCodec.UnmarshalSSZ(&f, input); err != nil {
		return err
	}
	next := DecisionRecovery{DecisionRecoveryRound: f.DecisionRecoveryRound}
	switch data := f.Evidence.Data.(type) {
	case SignedRecoveryNotice:
		next.ActualRecoveryNotice = &data
	case KeyRevealFaultLocator:
		next.KeyRevealFault = &data
	case signedNoticeWithKeyRevealFault:
		next.ActualRecoveryNotice, next.KeyRevealFault = &data.Notice, &data.Fault
	}
	if err := next.validate(); err != nil {
		return err
	}
	*d = next
	return nil
}

// SizeSSZ lets dynamic-ssz size the union before marshaling this value or a parent.
func (d DecisionRecovery) SizeSSZ() int {
	f, err := d.fields()
	if err != nil {
		return 0
	}
	size, err := sszCodec.SizeSSZ(&f)
	if err != nil {
		return 0
	}
	return size
}
