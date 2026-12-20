package state

import (
	"errors"
	"math"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"
)

type PendingKeyRecord struct {
	Request                   [protocol.HubItemBytes]byte
	PendingSinceH, ExpiresAtH uint64
}

type PendingKeySequences [MaxPendingKeyRequests]uint64

var errKeyRevealExpired = errors.New("pending key request expired")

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

func (s *BidState) pendingKeySequences() (PendingKeySequences, uint64, error) {
	count, err := s.PendingKeyCount()
	if err != nil {
		return PendingKeySequences{}, 0, err
	}
	sequences, exists := readLedgerValue[PendingKeySequences](&s.Tree, PendingKeySequencesNamespace, nil)
	if err := s.Tree.Err(); err != nil {
		return sequences, 0, err
	}
	if !exists {
		return sequences, 0, errors.New("missing pending key sequences")
	}
	var previous uint64
	for i, seq := range sequences {
		if uint64(i) < count {
			if seq <= previous || seq > s.ConsumedSequence {
				return sequences, 0, errors.New("invalid pending key sequence order")
			}
		} else if seq != 0 {
			return sequences, 0, errors.New("invalid pending key sequence padding")
		}
		previous = seq
	}
	return sequences, count, nil
}

func (s *BidState) storePendingKeySequences(sequences PendingKeySequences, count uint64) error {
	if err := storeLedgerValue(&s.Tree, PendingKeyCountNamespace, nil, &count); err != nil {
		return err
	}
	return storeLedgerValue(&s.Tree, PendingKeySequencesNamespace, nil, &sequences)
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

// RejectionReason is the authenticated final byte of a native request record.
type RejectionReason uint8

const (
	NoRejection RejectionReason = iota
	PendingKeyFull
	RegistrationFull
	KeyInUse
	BondBelowMinimum
	PendingRequestExists
	IndexExhausted
	RoleNotEligible
)

var rejectionNames = [...]string{"NONE", "PENDING_KEY_FULL", "REGISTRATION_FULL", "KEY_IN_USE", "BOND_BELOW_MINIMUM", "PENDING_REQUEST_EXISTS", "INDEX_EXHAUSTED", "ROLE_NOT_ELIGIBLE"}

func (reason RejectionReason) String() string { return rejectionNames[reason] }

func (r RequestRecord) ValidRejection() bool {
	rejectedKey := r.Status == Rejected && (protocol.HubRequest{Kind: r.Kind}).KeyRequest()
	return r.RejectionReason <= RoleNotEligible && (r.RejectionReason != NoRejection) == rejectedKey
}

func (s *BidState) creationRejection(r protocol.HubRequest) RejectionReason {
	switch {
	case r.Applicant == (common.Address{}) || r.Recipient == (common.Address{}) || r.Beneficiary == (common.Address{}):
		return RoleNotEligible
	case len(s.Registered) >= protocol.MaxSequencers:
		return RegistrationFull
	case s.HasSequencerIndex && s.LastSequencerIndex == math.MaxUint64:
		return IndexExhausted
	case s.keyInUse(r.KeyID):
		return KeyInUse
	case r.GweiAmount < s.MinBond:
		return BondBelowMinimum
	}
	return NoRejection
}

func (s *BidState) stageKeyRequest(c RequestContext, r protocol.HubRequest, rec *RequestRecord, transferred bool) error {
	if r.KeyID == ([32]byte{}) {
		return errors.New("empty Hub key commitment")
	}
	switch r.Kind {
	case protocol.CreateSequencer:
		if rec.RejectionReason = s.creationRejection(r); rec.RejectionReason != NoRejection {
			return s.Tree.Err()
		}
	case protocol.SetSequencerKey:
		if !c.Parent.HasMemberIndex(r.Entity) {
			return nil
		}
		member, exists, err := s.loadMember(r.Entity)
		if err != nil {
			return err
		}
		parent, _, err := c.Parent.MemberAt(r.Entity)
		if err != nil {
			return err
		}
		if !exists || parent.CreationHeight >= r.EnqueuedHeight || transferred || parent.Owner != Address(r.Applicant) || member.Owner != parent.Owner ||
			member.Exiting || !c.Parent.IsRegistered(r.Entity) || !s.IsRegistered(r.Entity) {
			return nil
		}
	case protocol.AppointValidator:
		if r.Recipient == (common.Address{}) {
			return nil
		}
	}
	if r.Kind != protocol.CreateSequencer && s.keyInUse(r.KeyID) {
		rec.RejectionReason = KeyInUse
		return s.Tree.Err()
	}
	return s.admitPendingKey(c, r, rec)
}

func (s *BidState) admitPendingKey(c RequestContext, r protocol.HubRequest, rec *RequestRecord) error {
	namespace, key := pendingKeyIndex(r)
	sequence, err := s.pendingKeyIndex(namespace, key)
	if sequence != 0 {
		rec.RejectionReason = PendingRequestExists
	}
	if err != nil || sequence != 0 {
		return err
	}
	sequences, count, err := s.pendingKeySequences()
	if count == MaxPendingKeyRequests {
		rec.RejectionReason = PendingKeyFull
	}
	if err != nil || count == MaxPendingKeyRequests {
		return err
	}
	timeout := c.Parent.KeyRevealTimeout
	if timeout < MinKeyRevealTimeout || timeout > MaxKeyRevealTimeout {
		return errors.New("invalid frozen key reveal timeout")
	}
	if c.Height > math.MaxUint64-timeout || r.Kind == protocol.CreateSequencer && r.GweiAmount > math.MaxUint64-s.Custody.BondGwei {
		return nil
	}
	encoded, err := r.Encode()
	if err != nil {
		return err
	}
	record := PendingKeyRecord{encoded, c.Height, c.Height + timeout}
	if err = storeItem(&s.Tree, PendingKeyNamespace, r.Sequence, &record); err != nil {
		return err
	}
	if err = storeLedgerValue(&s.Tree, namespace, key, &r.Sequence); err != nil {
		return err
	}
	sequences[count] = r.Sequence
	rec.Status, rec.PendingSinceH, rec.ExpiresAtH = PendingKey, record.PendingSinceH, record.ExpiresAtH
	return s.storePendingKeySequences(sequences, count+1)
}

func (s *BidState) PendingKeyRequest(sequence uint64) (protocol.HubRequest, error) {
	r, _, err := s.loadPendingKey(sequence)
	return r, err
}

// PendingKeyRequestAt authenticates the parent request before classifying its deadline.
func (s *BidState) PendingKeyRequestAt(sequence, height uint64) (protocol.HubRequest, error) {
	r, rec, err := s.loadPendingKey(sequence)
	if err != nil {
		return r, err
	}
	sequences, count, err := s.pendingKeySequences()
	if err != nil {
		return protocol.HubRequest{}, err
	}
	if _, found := slices.BinarySearch(sequences[:count], sequence); !found {
		return protocol.HubRequest{}, errors.New("inconsistent pending key enumeration")
	}
	if height <= rec.PendingSinceH {
		return protocol.HubRequest{}, errors.New("pending key admission is not before candidate")
	}
	if height >= rec.ExpiresAtH {
		return protocol.HubRequest{}, errKeyRevealExpired
	}
	return r, nil
}

func (s *BidState) loadPendingKey(sequence uint64) (protocol.HubRequest, RequestRecord, error) {
	rec, ok := s.Request(sequence)
	var zero protocol.HubRequest
	if err := s.Tree.Err(); err != nil {
		return zero, rec, err
	}
	if !ok || rec.Sequence != sequence || rec.Status < Rejected || rec.Status > Expired {
		return zero, rec, errors.New("inconsistent request record")
	}
	if rec.Status != PendingKey {
		return zero, rec, errNotPending
	}
	pending := readItem[PendingKeyRecord](&s.Tree, PendingKeyNamespace, sequence)
	if err := s.Tree.Err(); err != nil {
		return zero, rec, err
	}
	r, err := s.Schedule.DecodeHubItem(pending.Request[:])
	if err != nil {
		return zero, rec, err
	}
	if !r.KeyRequest() || r.Sequence != sequence || r.Kind != rec.Kind ||
		r.Instance != s.Tree.network || r.KeyID == ([32]byte{}) || r.Entity != rec.Entity || r.GweiAmount != rec.Amount ||
		Address(r.Applicant) != rec.Applicant || Address(r.Recipient) != rec.Recipient ||
		rec.PendingSinceH != pending.PendingSinceH || rec.ExpiresAtH != pending.ExpiresAtH ||
		rec.PendingSinceH < r.EnqueuedHeight || !rec.hasKeyDeadline() {
		return zero, rec, errors.New("inconsistent pending key request")
	}
	namespace, key := pendingKeyIndex(r)
	index, err := s.pendingKeyIndex(namespace, key)
	if err != nil {
		return zero, rec, err
	}
	if index != sequence {
		return zero, rec, errors.New("inconsistent pending key reverse index")
	}
	return r, rec, nil
}

func (r RequestRecord) hasKeyDeadline() bool {
	return r.PendingSinceH > 0 && r.ExpiresAtH > r.PendingSinceH &&
		r.ExpiresAtH-r.PendingSinceH >= MinKeyRevealTimeout &&
		r.ExpiresAtH-r.PendingSinceH <= MaxKeyRevealTimeout
}

func (s *BidState) expirePendingKeys(height uint64, outcomes *EndBlockResolution) error {
	sequences, count, err := s.pendingKeySequences()
	if err != nil {
		return err
	}
	for _, seq := range sequences[:count] {
		r, rec, err := s.loadPendingKey(seq)
		if err != nil {
			return err
		}
		if rec.PendingSinceH >= height {
			return errors.New("inconsistent parent pending key lifecycle")
		}
		if height >= rec.ExpiresAtH {
			rec.Status = Expired
			if err := s.finishPendingKey(r, &rec); err != nil {
				return err
			}
			outcomes.resolveKey(r, KeyRevealFeeRefundTip, false)
		}
	}
	return nil
}

func (s *BidState) finishPendingKey(r protocol.HubRequest, terminal *RequestRecord) error {
	namespace, key := pendingKeyIndex(r)
	sequence, err := s.pendingKeyIndex(namespace, key)
	if err != nil {
		return err
	}
	sequences, count, err := s.pendingKeySequences()
	if err != nil {
		return err
	}
	position, found := slices.BinarySearch(sequences[:count], r.Sequence)
	if sequence != r.Sequence || !found {
		return errors.New("inconsistent pending key index")
	}
	s.Tree.removeTyped(PendingKeyNamespace, indexKey(r.Sequence))
	s.Tree.removeTyped(namespace, key)
	if err := s.Tree.Err(); err != nil {
		return err
	}
	copy(sequences[position:], sequences[position+1:count])
	sequences[count-1] = 0
	if err := s.storePendingKeySequences(sequences, count-1); err != nil {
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
	outcomes.resolveKey(r, KeyRevealFeeRefundTip, false)
	return nil
}

func (o *EndBlockResolution) resolveKey(r protocol.HubRequest, action KeyRevealFeeAction, accepted bool) {
	o.KeyRevealFees = append(o.KeyRevealFees, KeyRevealFeeResolution{Sequence: r.Sequence, Action: action})
	if r.Kind == protocol.CreateSequencer && action != KeyRevealFeeAdmit {
		o.Deposits = append(o.Deposits, protocol.DepositResolution{Request: r, Accepted: accepted})
	}
}

// PendingKeyWindow reports installed demand and the earliest cleanup height.
// Timeouts are frozen by each admission so deadlines need not follow Sequence.
func (s BidState) PendingKeyWindow() (uint64, uint64, error) {
	seqs, count, err := s.pendingKeySequences()
	if err != nil {
		return 0, 0, err
	}
	var first uint64
	for _, seq := range seqs[:count] {
		rec, ok := s.Request(seq)
		if !ok || rec.Status != PendingKey {
			return 0, 0, errors.New("missing pending key request")
		}
		if first == 0 || rec.ExpiresAtH < first {
			first = rec.ExpiresAtH
		}
	}
	return count, first, nil
}
