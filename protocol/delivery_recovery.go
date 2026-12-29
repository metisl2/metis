package protocol

import (
	"bytes"
	"errors"

	dynssz "github.com/pk910/dynamic-ssz"
)

// DeliveryRecovery carries the authenticated window of a live delivery.
type DeliveryRecovery struct {
	RecoveryRound uint64
	Notice        *SignedRecoveryNotice
}

func (d DeliveryRecovery) Clone() DeliveryRecovery {
	if d.Notice != nil {
		notice := *d.Notice
		notice.OriginalHeightValidatorSignature = bytes.Clone(notice.OriginalHeightValidatorSignature)
		d.Notice = &notice
	}
	return d
}

type deliveryEvidence = dynssz.Union[struct {
	None   dynssz.None
	Notice SignedRecoveryNotice
}]

type deliveryRecoveryFields struct {
	RecoveryRound uint64
	Evidence      deliveryEvidence
}

var ErrDeliveryRecovery = errors.New("round zero requires no notice; a positive round requires a notice of the same round")

func (d DeliveryRecovery) validate() error {
	if d.Notice == nil {
		if d.RecoveryRound == 0 {
			return nil
		}
	} else if d.RecoveryRound != 0 && d.Notice.Notice.RecoveryRound == d.RecoveryRound {
		return nil
	}
	return ErrDeliveryRecovery
}

func (d DeliveryRecovery) fields() (deliveryRecoveryFields, error) {
	if err := d.validate(); err != nil {
		return deliveryRecoveryFields{}, err
	}
	f := deliveryRecoveryFields{RecoveryRound: d.RecoveryRound}
	if d.Notice != nil {
		f.Evidence = deliveryEvidence{Variant: 1, Data: *d.Notice}
	}
	return f, nil
}

func (d DeliveryRecovery) MarshalSSZ() ([]byte, error) {
	f, err := d.fields()
	if err != nil {
		return nil, err
	}
	return sszCodec.MarshalSSZ(&f)
}

func (d DeliveryRecovery) HashTreeRoot() ([32]byte, error) {
	f, err := d.fields()
	if err != nil {
		return [32]byte{}, err
	}
	return sszCodec.HashTreeRoot(&f)
}

func (d *DeliveryRecovery) UnmarshalSSZ(input []byte) error {
	var f deliveryRecoveryFields
	if err := sszCodec.UnmarshalSSZ(&f, input); err != nil {
		return err
	}
	next := DeliveryRecovery{RecoveryRound: f.RecoveryRound}
	switch data := f.Evidence.Data.(type) {
	case SignedRecoveryNotice:
		next.Notice = &data
	}
	if err := next.validate(); err != nil {
		return err
	}
	*d = next
	return nil
}

// SizeSSZ lets dynamic-ssz size the union before marshaling this value or a parent.
func (d DeliveryRecovery) SizeSSZ() int {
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

// WindowStart resolves this live authorization against its original Selection.
func (d DeliveryRecovery) WindowStart(selected Selection) uint64 {
	if d.Notice != nil {
		return d.Notice.Notice.WindowStart
	}
	return selected.SignedTime
}
