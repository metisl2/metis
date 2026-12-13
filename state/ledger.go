package state

import (
	"container/heap"
	"encoding/binary"
	"errors"
	"math"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"

	"github.com/metisl2/metis/protocol"
)

const (
	ValidatorNamespace                  uint16 = 3
	IdentityNamespace                   uint16 = 4
	AuctionNamespace                    uint16 = 6
	QueueNamespace                      uint16 = 8
	LastIndexNamespace                  uint16 = 10
	NominationNamespace                 uint16 = 12
	HeapNamespace                       uint16 = 13
	EconomicsNamespace                  uint16 = 15
	DANamespace                         uint16 = 16
	RequestRecordNamespace              uint16 = 18
	PaymentItemNamespace                uint16 = 19
	HeapNodeNamespace                   uint16 = 20
	OutboxNamespace                     uint16 = 21
	KeyRecordNamespace                  uint16 = 22
	PendingKeyNamespace                 uint16 = 23
	PendingCreationByApplicantNamespace uint16 = 24
	PendingRotationBySequencerNamespace uint16 = 25
	PendingValidatorKeyNamespace        uint16 = 26
	PendingKeyCountNamespace            uint16 = 27
	PendingKeySequencesNamespace        uint16 = 28
	ExecutionNamespace                  uint16 = 29
	MaxPendingPrincipal                        = 1<<31 - 1 // Fixed bound for consensus heap indexes across architectures.
	PaymentLimit                               = 16
	MaturityLimit                              = 16
)

type Identity struct {
	Key                protocol.KeyRecord
	Owner, Beneficiary Address
	Permission         bool
	CreationHeight     uint64
}

// SequencerRole is the SMT value. The witness supplies the referenced public key.
type SequencerRole struct {
	KeyID              protocol.Hash
	Owner, Beneficiary Address
	Permission         bool
	CreationHeight     uint64
}

func (m Identity) Role(id protocol.Hash) SequencerRole {
	return SequencerRole{id, m.Owner, m.Beneficiary, m.Permission, m.CreationHeight}
}

type Nomination struct {
	Nominee         Address
	RequestSequence uint64
}

// CommitOutbox installs the enabled contract's checkpoint under its fixed state key.
// Before enablement the leaf is absent. Consensus-only outcomes retain the parent tree.
func (s *BidState) CommitOutbox(box protocol.OutboxCheckpoint) error {
	if !box.Present {
		return nil
	}
	value := struct {
		Identity, Root protocol.Hash
		Count          uint64
	}{protocol.Hash(box.Identity), protocol.Hash(box.Root), box.Count}
	return putValue(&s.Tree, OutboxNamespace, nil, &value)
}

type ValidatorRole struct {
	KeyID       protocol.Hash
	Beneficiary Address
}
type RequestRecord struct {
	ID                                           [32]byte
	Sequence, Entity, Amount, MatureAt, EnqueueE uint64
	AcceptedHeight, AcceptedTime, QueuePosition  uint64
	PendingSinceH, ExpiresAtH                    uint64
	Kind, Status                                 uint8
	Applicant, Recipient                         Address
}

const (
	Rejected uint8 = iota + 1
	Accepted
	Reserved
	Paid
	PendingKey
	Cancelled
	Expired
)

type PaymentMeta struct{ Head, Tail, NextIndex uint64 }
type maturityNode struct{ At, Sequence uint64 }
type Ledger struct {
	Meta     PaymentMeta
	HeapSize uint64
}

// The heap operates directly on authenticated position keys. container/heap
// touches only a logarithmic path on push/pop.
type maturityHeap struct{ s *BidState }

func (h maturityHeap) Len() int { return int(h.s.Ledger.HeapSize) } // #nosec G115 -- bounded by accepted sequences and validated heap limit.
func (h maturityHeap) node(i int) maturityNode {
	return readItem[maturityNode](&h.s.Tree, HeapNodeNamespace, uint64(i))
} // #nosec G115 -- heap indexes are nonnegative.
func (h maturityHeap) Less(i, j int) bool {
	a, b := h.node(i), h.node(j)
	return a.At < b.At || a.At == b.At && a.Sequence < b.Sequence
}
func (h maturityHeap) set(i int, n maturityNode) {
	if err := storeItem(&h.s.Tree, HeapNodeNamespace, uint64(i), &n); err != nil {
		h.s.Tree.fault = err
	}
} // #nosec G115 -- heap indexes are nonnegative.
func (h maturityHeap) Swap(i, j int) {
	if i != j {
		a, b := h.node(i), h.node(j)
		h.set(i, b)
		h.set(j, a)
	}
}
func (h maturityHeap) Push(x any) { h.set(h.Len(), x.(maturityNode)); h.s.Ledger.HeapSize++ }
func (h maturityHeap) Pop() any {
	h.s.Ledger.HeapSize--
	n := h.node(h.Len())
	h.s.Tree.removeTyped(HeapNodeNamespace, indexKey(h.s.Ledger.HeapSize))
	return n
}

func storeItem[T any](tree *Tree, ns uint16, index uint64, value *T) error {
	return storeLedgerValue(tree, ns, indexKey(index), value)
}

func storeLedgerValue[T any](tree *Tree, ns uint16, key []byte, value *T) error {
	data, err := nativeCodec.MarshalSSZ(value)
	if err != nil {
		return err
	}
	root, err := nativeCodec.HashTreeRoot(value)
	if err != nil {
		return err
	}
	_, err = tree.PutLedgerValue(ns, key, root, data)
	return err
}

func readItem[T any](tree *Tree, ns uint16, index uint64) T {
	v, exists := readLedgerValue[T](tree, ns, indexKey(index))
	if tree.Err() == nil && !exists {
		tree.fault = errors.New("missing native ledger item")
	}
	return v
}

func readLedgerValue[T any](tree *Tree, ns uint16, key []byte) (v T, exists bool) {
	path := hash(keyDomain, tree.network[:], le16(ns), key)
	n := tree.leafAt(path)
	if tree.Err() != nil || n == nil {
		return
	}
	if err := nativeCodec.UnmarshalSSZ(&v, n.data); err != nil {
		tree.fault = err
		return
	}
	root, err := nativeCodec.HashTreeRoot(&v)
	if err != nil || hash(leafDomain, path[:], le16(ns), le16(1), root[:]) != n.hash {
		tree.fault = errors.New("invalid native ledger preimage")
		return
	}
	return v, true
}
func (s *BidState) Request(sequence uint64) (RequestRecord, bool) {
	if sequence == 0 || sequence > s.ConsumedSequence {
		return RequestRecord{}, false
	}
	r := readItem[RequestRecord](&s.Tree, RequestRecordNamespace, sequence)
	return r, s.Tree.Err() == nil
}

func putValue[T any](tree *Tree, ns uint16, key []byte, value *T) error {
	root, err := nativeCodec.HashTreeRoot(value)
	if err != nil {
		return err
	}
	_, err = tree.PutTypedValue(ns, key, root)
	return err
}
func indexKey(i uint64) []byte { return binary.LittleEndian.AppendUint64(nil, i) }

func (s *BidState) commitKey(key protocol.KeyRecord) (protocol.Hash, error) {
	id := key.KeyID
	root, err := nativeCodec.HashTreeRoot(&key)
	if err != nil {
		return id, err
	}
	data, err := nativeCodec.MarshalSSZ(&key)
	if err != nil {
		return id, err
	}
	_, err = s.Tree.PutLedgerValue(KeyRecordNamespace, id[:], root, data)
	return id, err
}

func (s *BidState) putMember(index uint64, m Member) error {
	k := indexKey(index)
	id, err := s.commitKey(m.Key)
	if err != nil {
		return err
	}
	role := m.Role(id)
	if err := putValue(&s.Tree, IdentityNamespace, k, &role); err != nil {
		return err
	}
	if err := putValue(&s.Tree, NominationNamespace, k, &m.Nomination); err != nil {
		return err
	}
	if err := putValue(&s.Tree, DisciplineNamespace, k, &m.Discipline); err != nil {
		return err
	}
	return s.writeBalances(index, m)
}

// Qualify applies the bond threshold and irreversible exit rules to a member.
func (m *Member) Qualify(minimum uint64) {
	if m.ActiveGwei >= minimum {
		m.EverQualified = true
	} else if m.EverQualified {
		m.Exiting = true
	}
	m.Exited = m.Exiting && m.ActiveGwei == 0 && m.PendingGwei == 0
}
func (s *BidState) qualifyMembers() error {
	for index, m := range s.Members {
		prior := m
		m.Qualify(s.MinBond)
		if m.Bond == prior.Bond && m.Discipline == prior.Discipline {
			continue
		}
		s.Members[index] = m
		key := indexKey(index)
		if m.Bond != prior.Bond {
			if err := putValue(&s.Tree, SequencerBondNamespace, key, &m.Bond); err != nil {
				return err
			}
		}
		if m.Discipline != prior.Discipline {
			if err := putValue(&s.Tree, DisciplineNamespace, key, &m.Discipline); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *BidState) commitConfig() error {
	id, err := s.commitKey(s.ValidatorKey)
	if err != nil {
		return err
	}
	role := ValidatorRole{id, s.Validator}
	if err := putValue(&s.Tree, ValidatorNamespace, nil, &role); err != nil {
		return err
	}
	params := struct{ MinBond, MaxBid uint64 }{s.MinBond, s.MaxBid}
	if err := putValue(&s.Tree, AuctionNamespace, nil, &params); err != nil {
		return err
	}
	econ := struct{ Slash, Reward, Jail, Delay, KeyRevealTimeout uint64 }{s.SlashGwei, s.FixedReward, s.JailSeconds, s.Delay, s.KeyRevealTimeout}
	if err := putValue(&s.Tree, EconomicsNamespace, nil, &econ); err != nil {
		return err
	}
	if err := putValue(&s.Tree, ExecutionNamespace, nil, &s.Execution); err != nil {
		return err
	}
	if err := putValue(&s.Tree, DANamespace, nil, &s.DA); err != nil {
		return err
	}
	last := uint64(len(s.Members))
	return putValue(&s.Tree, LastIndexNamespace, nil, &last)
}

func (s *BidState) appendPayment(rec *RequestRecord, e uint64) error {
	if s.Ledger.Meta.Tail == math.MaxUint64 {
		return errors.New("payment queue exhausted")
	}
	rec.EnqueueE = e
	rec.QueuePosition = s.Ledger.Meta.Tail
	if err := storeItem(&s.Tree, PaymentItemNamespace, s.Ledger.Meta.Tail, &rec.Sequence); err != nil {
		return err
	}
	s.Ledger.Meta.Tail++
	return nil
}

func (s *BidState) reserveRequest(r protocol.HubRequest, rec *RequestRecord, time, e, delay, minimum uint64, owner bool) (bool, error) {
	if rec.Amount == 0 || rec.Recipient == (Address{}) {
		return false, nil
	}
	if r.Kind == protocol.WithdrawPrincipal {
		m := s.Members[r.Entity]
		if !owner || m.ActiveGwei < rec.Amount || time > math.MaxUint64-delay || delay != 0 && s.Ledger.HeapSize >= MaxPendingPrincipal {
			return false, nil
		}
		m.ActiveGwei -= rec.Amount
		m.PendingGwei += rec.Amount
		m.Qualify(minimum)
		s.Members[r.Entity] = m
		s.Custody.UnpaidPrincipalGwei += rec.Amount
		s.Custody.BondGwei -= rec.Amount
		if err := s.putMember(r.Entity, m); err != nil {
			return false, err
		}
		rec.MatureAt = time + delay
		if delay != 0 {
			heap.Push(maturityHeap{s}, maturityNode{rec.MatureAt, r.Sequence})
			return true, nil
		}
	} else {
		ok, err := s.reserveReward(rec)
		if !ok || err != nil {
			return ok, err
		}
	}
	return true, s.appendPayment(rec, e)
}

func (s *BidState) reserveReward(rec *RequestRecord) (bool, error) {
	if rec.Kind == protocol.ClaimBid && rec.Entity != 0 || rec.Kind == protocol.ClaimReward && rec.Entity == 0 {
		return false, nil
	}
	key := rec.rewardKey()
	v, found, err := s.Tree.Get(key)
	if err != nil {
		return false, err
	}
	amount := uint256.NewInt(rec.Amount)
	if !found || new(uint256.Int).Sub(&v.Total, &v.Reserved).Lt(amount) {
		return false, nil
	}
	if err = s.Tree.Apply([]Operation{{Key: key, Action: Reserve, Amount: *amount}}); err != nil {
		return false, err
	}
	return true, nil
}

func (r RequestRecord) rewardKey() RewardKey {
	kind := SequencerRewardClaimable
	if r.Kind == protocol.ClaimBid {
		kind = ValidatorBidClaimable
	}
	return RewardKey{kind, r.Entity, r.Applicant}
}

// BeginNormal isolates the shared height transition and freezes the withdrawals
// to apply after user transactions. Newly matured payments are still in the heap.
func (parent BidState) BeginNormal(index, amount, e uint64) (BidState, types.Withdrawals, error) {
	if err := parent.ValidateBid(index, amount); err != nil {
		return BidState{}, nil, err
	}
	next, err := parent.beginHeight()
	if err != nil {
		return BidState{}, nil, err
	}
	withdrawals, err := next.payParent(e)
	return next, withdrawals, err
}
func (s *BidState) payParent(e uint64) (types.Withdrawals, error) {
	l := &s.Ledger
	output := types.Withdrawals{}
	for len(output) < PaymentLimit && l.Meta.Head < l.Meta.Tail {
		seq := readItem[uint64](&s.Tree, PaymentItemNamespace, l.Meta.Head)
		r, ok := s.Request(seq)
		if err := s.Tree.Err(); err != nil {
			return nil, err
		}
		if !ok {
			return nil, errors.New("missing FIFO request")
		}
		if r.Status != Reserved || r.EnqueueE >= e || r.QueuePosition != l.Meta.Head || l.Meta.NextIndex == math.MaxUint64 {
			return nil, errors.New("invalid parent payment")
		}
		output = append(output, &types.Withdrawal{Index: l.Meta.NextIndex, Validator: r.Entity, Address: common.Address(r.Recipient), Amount: r.Amount})
		if r.Kind == protocol.WithdrawPrincipal {
			m := s.Members[r.Entity]
			m.PendingGwei -= r.Amount
			m.Qualify(s.MinBond)
			s.Members[r.Entity] = m
			s.Custody.UnpaidPrincipalGwei -= r.Amount
			if err := s.putMember(r.Entity, m); err != nil {
				return nil, err
			}
		} else if err := s.Tree.Apply([]Operation{{Key: r.rewardKey(), Action: Pay, Amount: *uint256.NewInt(r.Amount)}}); err != nil {
			return nil, err
		}
		r.Status = Paid
		if err := storeItem(&s.Tree, RequestRecordNamespace, seq, &r); err != nil {
			return nil, err
		}
		s.Tree.removeTyped(PaymentItemNamespace, indexKey(l.Meta.Head))
		l.Meta.Head++
		l.Meta.NextIndex++
	}
	return output, s.Tree.Err()
}

func (s *BidState) matureParent(time, e uint64) error {
	h := maturityHeap{s}
	for count := 0; count < MaturityLimit && h.Len() > 0 && h.node(0).At <= time; count++ {
		x := heap.Pop(h).(maturityNode)
		r, ok := s.Request(x.Sequence)
		if err := s.Tree.Err(); err != nil {
			return err
		}
		if !ok || r.Status != Reserved || r.MatureAt != x.At {
			return errors.New("invalid maturity record")
		}
		if err := s.appendPayment(&r, e); err != nil {
			return err
		}
		if err := storeItem(&s.Tree, RequestRecordNamespace, r.Sequence, &r); err != nil {
			return err
		}
	}
	return s.Tree.Err()
}

func (s *BidState) CommitLedger() error {
	if err := putValue(&s.Tree, QueueNamespace, nil, &s.Ledger.Meta); err != nil {
		return err
	}
	if err := putValue(&s.Tree, HeapNamespace, nil, &s.Ledger.HeapSize); err != nil {
		return err
	}
	return putValue(&s.Tree, HubConsumptionNamespace, nil, &s.ConsumedSequence)
}
