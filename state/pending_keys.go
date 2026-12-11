package state

import (
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

// PendingCreationByApplicant, PendingRotationBySequencer and PendingValidatorKey
// return zero for an authenticated absence.
func (s *BidState) PendingCreationByApplicant(applicant common.Address) (uint64, error) {
	return s.pendingKeyIndex(PendingCreationByApplicantNamespace, applicant[:])
}

func (s *BidState) PendingRotationBySequencer(index uint64) (uint64, error) {
	return s.pendingKeyIndex(PendingRotationBySequencerNamespace, indexKey(index))
}

func (s *BidState) PendingValidatorKey() (uint64, error) {
	return s.pendingKeyIndex(PendingValidatorKeyNamespace, nil)
}

func (s *BidState) PendingKeyCount() (uint64, error) {
	count, exists := readLedgerValue[uint64](&s.Tree, PendingKeyCountNamespace, nil)
	if err := s.Tree.Err(); err != nil {
		return 0, err
	}
	if !exists || count > MaxPendingKeyRequests {
		return 0, errors.New("invalid pending key count")
	}
	return count, nil
}

func (s *BidState) pendingKeyIndex(namespace uint16, key []byte) (uint64, error) {
	sequence, exists := readLedgerValue[uint64](&s.Tree, namespace, key)
	if err := s.Tree.Err(); err != nil {
		return 0, err
	}
	if exists && (sequence == 0 || sequence > s.ConsumedSequence) {
		return 0, errors.New("invalid pending key index sequence")
	}
	return sequence, nil
}

func pendingKeyIndex(r protocol.HubRequest) (uint16, []byte) {
	switch r.Kind {
	case protocol.CreateSequencer:
		return PendingCreationByApplicantNamespace, r.Applicant[:]
	case protocol.SetSequencerKey:
		return PendingRotationBySequencerNamespace, indexKey(r.Entity)
	case protocol.AppointValidator:
		return PendingValidatorKeyNamespace, nil
	default:
		panic("non-key Hub request")
	}
}

func (s *BidState) canCreateSequencer(r protocol.HubRequest) bool {
	return len(s.Members) < protocol.MaxSequencers && !s.keyInUse(r.KeyID, 0) &&
		r.Applicant != (common.Address{}) && r.Recipient != (common.Address{}) && r.Beneficiary != (common.Address{}) &&
		r.GweiAmount != 0 && r.GweiAmount <= math.MaxUint64-s.Custody.BondGwei
}

func (s *BidState) stageKeyRequest(c RequestContext, r protocol.HubRequest, rec *RequestRecord, transferred bool) error {
	if r.KeyID == ([32]byte{}) {
		return errors.New("empty Hub key commitment")
	}
	switch r.Kind {
	case protocol.CreateSequencer:
		if !s.canCreateSequencer(r) {
			return nil
		}
	case protocol.SetSequencerKey:
		parent, exists := c.Parent.Members[r.Entity]
		member := s.Members[r.Entity]
		if !exists || transferred || parent.Owner != Address(r.Applicant) || member.Owner != parent.Owner ||
			member.Exiting || member.Key.KeyID == r.KeyID || s.keyInUse(r.KeyID, r.Entity) {
			return nil
		}
	case protocol.AppointValidator:
		if r.Recipient == (common.Address{}) || s.keyInUse(r.KeyID, 0) {
			return nil
		}
	}
	namespace, key := pendingKeyIndex(r)
	sequence, err := s.pendingKeyIndex(namespace, key)
	if err != nil || sequence != 0 {
		return err
	}
	count, err := s.PendingKeyCount()
	if err != nil || count == MaxPendingKeyRequests {
		return err
	}
	encoded, err := r.Encode()
	if err != nil {
		return err
	}
	if err = storeItem(&s.Tree, PendingKeyNamespace, r.Sequence, &encoded); err != nil {
		return err
	}
	if err = storeLedgerValue(&s.Tree, namespace, key, &r.Sequence); err != nil {
		return err
	}
	count++
	rec.Status = PendingKey
	return storeLedgerValue(&s.Tree, PendingKeyCountNamespace, nil, &count)
}

func (s *BidState) PendingKeyRequest(sequence uint64) (protocol.HubRequest, error) {
	rec, ok := s.Request(sequence)
	if err := s.Tree.Err(); err != nil {
		return protocol.HubRequest{}, err
	}
	if !ok {
		return protocol.HubRequest{}, errNotPending
	}
	if rec.Sequence != sequence || rec.Status < Rejected || rec.Status > Cancelled {
		return protocol.HubRequest{}, errors.New("inconsistent request record")
	}
	if rec.Status != PendingKey {
		return protocol.HubRequest{}, errNotPending
	}
	encoded := readItem[[protocol.HubItemBytes]byte](&s.Tree, PendingKeyNamespace, sequence)
	if err := s.Tree.Err(); err != nil {
		return protocol.HubRequest{}, err
	}
	r, err := protocol.DecodeStoredRequest(encoded)
	if err != nil {
		return protocol.HubRequest{}, err
	}
	if !r.KeyRequest() || r.Sequence != sequence || r.Kind != rec.Kind ||
		r.Instance != s.Tree.network || r.KeyID == ([32]byte{}) || r.Entity != rec.Entity || r.GweiAmount != rec.Amount ||
		Address(r.Applicant) != rec.Applicant || Address(r.Recipient) != rec.Recipient {
		return protocol.HubRequest{}, errors.New("inconsistent pending key request")
	}
	return r, nil
}

func (s *BidState) finishPendingKey(r protocol.HubRequest, terminal *RequestRecord) error {
	namespace, key := pendingKeyIndex(r)
	sequence, err := s.pendingKeyIndex(namespace, key)
	if err != nil {
		return err
	}
	count, err := s.PendingKeyCount()
	if err != nil {
		return err
	}
	if sequence != r.Sequence || count == 0 {
		return errors.New("inconsistent pending key index")
	}
	s.Tree.removeTyped(PendingKeyNamespace, indexKey(r.Sequence))
	s.Tree.removeTyped(namespace, key)
	if err := s.Tree.Err(); err != nil {
		return err
	}
	count--
	if err := storeLedgerValue(&s.Tree, PendingKeyCountNamespace, nil, &count); err != nil {
		return err
	}
	return storeItem(&s.Tree, RequestRecordNamespace, r.Sequence, terminal)
}

func (s *BidState) cancelPendingKey(r protocol.HubRequest, outcomes *EndBlockResolution) error {
	rec, ok := s.Request(r.Sequence)
	if !ok || rec.Status != PendingKey {
		return errors.New("missing working pending key request")
	}
	rec.Status = Cancelled
	if err := s.finishPendingKey(r, &rec); err != nil {
		return err
	}
	outcomes.resolveKey(r, KeyRevealFeeRefund, false)
	return nil
}

func (s *BidState) cancelKeyRequest(cancel protocol.HubRequest, outcomes *EndBlockResolution) (bool, error) {
	if err := cancel.ValidateCancel(); err != nil {
		return false, err
	}
	r, err := s.PendingKeyRequest(cancel.Values[0])
	if errors.Is(err, errNotPending) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	ownerAuthorized := cancel.Values[1] == 1
	switch r.Kind {
	case protocol.CreateSequencer:
		if !ownerAuthorized && cancel.Applicant != r.Applicant {
			return false, nil
		}
	case protocol.SetSequencerKey:
		if cancel.Applicant != r.Applicant && Address(cancel.Applicant) != s.Members[r.Entity].Owner {
			return false, nil
		}
	case protocol.AppointValidator:
		if !ownerAuthorized {
			return false, nil
		}
	}
	return true, s.cancelPendingKey(r, outcomes)
}

func (o *EndBlockResolution) resolveKey(r protocol.HubRequest, action KeyRevealFeeAction, accepted bool) {
	o.KeyRevealFees = append(o.KeyRevealFees, KeyRevealFeeResolution{Sequence: r.Sequence, Action: action})
	if r.Kind == protocol.CreateSequencer {
		o.Deposits = append(o.Deposits, protocol.DepositResolution{Request: r, Accepted: accepted})
	}
}
