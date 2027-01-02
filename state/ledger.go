package state

import (
	"container/heap"
	"encoding/binary"
	"errors"
	"math"

	"crypto/sha256"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"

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
	SequencerByKeyNamespace             uint16 = 31
	RegisteredNamespace                 uint16 = 32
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
	RejectionReason                              RejectionReason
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

// ErrInvalidLedgerPreimage indicates that a decoded ledger value failed authentication against its leaf.
var ErrInvalidLedgerPreimage = errors.New("invalid native ledger preimage")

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
		tree.fault = ErrInvalidLedgerPreimage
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
	if err := storeLedgerValue(&s.Tree, IdentityNamespace, k, &role); err != nil {
		return err
	}
	if err := storeLedgerValue(&s.Tree, NominationNamespace, k, &m.Nomination); err != nil {
		return err
	}
	if err := storeLedgerValue(&s.Tree, DisciplineNamespace, k, &m.Discipline); err != nil {
		return err
	}
	if err := storeLedgerValue(&s.Tree, SequencerByKeyNamespace, id[:], &index); err != nil {
		return err
	}
	return s.writeBalances(index, m)
}

func (m Member) settled() bool { return m.Exiting && m.Bond == (Bond{}) }

func (s *BidState) IsRegistered(i uint64) bool {
	_, ok := slices.BinarySearch(s.Registered, i)
	return ok
}

func (s *BidState) HasMemberIndex(i uint64) bool {
	return s.HasSequencerIndex && i <= s.LastSequencerIndex
}

func (s *BidState) validateRegistered() error {
	if !s.HasSequencerIndex && s.LastSequencerIndex != 0 {
		return errors.New("noncanonical absent last index")
	}
	if len(s.Registered) > protocol.MaxSequencers {
		return errors.New("registration limit exceeded")
	}
	for j, i := range s.Registered {
		if _, ok := s.Members[i]; !ok || !s.HasMemberIndex(i) || j > 0 && s.Registered[j-1] >= i {
			return errors.New("invalid registered list")
		}
	}
	return nil
}

// MemberAt loads retired members on demand from authenticated SSZ preimages.
func (s *BidState) MemberAt(i uint64) (Member, bool, error) {
	if !s.HasMemberIndex(i) {
		return Member{}, false, nil
	}
	if m, ok := s.Members[i]; ok {
		return m, true, nil
	}
	role := readItem[SequencerRole](&s.Tree, IdentityNamespace, i)
	key, found := readLedgerValue[protocol.KeyRecord](&s.Tree, KeyRecordNamespace, role.KeyID[:])
	if !found || key.KeyID != role.KeyID {
		return Member{}, false, errors.New("missing member key")
	}
	m := Member{Identity: Identity{key, role.Owner, role.Beneficiary, role.Permission, role.CreationHeight}, Bond: readItem[Bond](&s.Tree, SequencerBondNamespace, i), Discipline: readItem[Discipline](&s.Tree, DisciplineNamespace, i), Nomination: readItem[Nomination](&s.Tree, NominationNamespace, i)}
	if !m.Exiting {
		return Member{}, false, errors.New("unregistered active member")
	}
	return m, true, s.Tree.Err()
}

func (s *BidState) loadMember(i uint64) (Member, bool, error) {
	if s.HasMemberIndex(i) && s.Tree.memberReads != nil {
		s.Tree.memberReads[i] = true
	}
	m, ok, err := s.MemberAt(i)
	if ok && err == nil {
		s.Members[i] = m
	}
	return m, ok, err
}

// RegisteredRoot packs four LE64 indices per chunk and mixes in the list length.
func RegisteredRoot(indices []uint64) (protocol.Hash, error) {
	if len(indices) > protocol.MaxSequencers {
		return protocol.Hash{}, errors.New("registration limit exceeded")
	}
	var buf [protocol.MaxSequencers * 8]byte
	for j, i := range indices {
		if j > 0 && indices[j-1] >= i {
			return protocol.Hash{}, errors.New("unordered registration")
		}
		binary.LittleEndian.PutUint64(buf[j*8:], i)
	}
	for size := len(buf); size > 32; size /= 2 {
		for i := 0; i < size; i += 64 {
			h := sha256.Sum256(buf[i : i+64])
			copy(buf[i/2:], h[:])
		}
	}
	clear(buf[32:64])
	binary.LittleEndian.PutUint64(buf[32:], uint64(len(indices)))
	return sha256.Sum256(buf[:64]), nil
}

const basisPoints = 10_000

func ValidAuction(minimum, maxBid, slash, cap, boost uint64) bool {
	return minimum > 0 && maxBid > 0 && slash <= basisPoints && cap > minimum && boost <= protocol.MaxBondBoostBPSLimit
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
	params := struct{ MinBond, MaxBid, MaxBondGwei, MaxBondBoostBPS uint64 }{s.MinBond, s.MaxBid, s.MaxBondGwei, s.MaxBondBoostBPS}
	if err := putValue(&s.Tree, AuctionNamespace, nil, &params); err != nil {
		return err
	}
	econ := struct{ Slash, Reward, Jail, Delay, KeyRevealTimeout uint64 }{s.SlashBPS, s.FixedReward, s.JailSeconds, s.Delay, s.KeyRevealTimeout}
	if err := putValue(&s.Tree, EconomicsNamespace, nil, &econ); err != nil {
		return err
	}
	if err := putValue(&s.Tree, ExecutionNamespace, nil, &s.Execution); err != nil {
		return err
	}
	if err := putValue(&s.Tree, DANamespace, nil, &s.DA); err != nil {
		return err
	}
	if !s.HasSequencerIndex {
		s.Tree.removeTyped(LastIndexNamespace, nil)
	} else if err := putValue(&s.Tree, LastIndexNamespace, nil, &s.LastSequencerIndex); err != nil {
		return err
	}
	root, err := RegisteredRoot(s.Registered)
	if err != nil {
		return err
	}
	_, err = s.Tree.PutTypedValue(RegisteredNamespace, nil, root)
	return err
}

func (r RequestRecord) isPrincipal() bool {
	return r.Kind == protocol.WithdrawPrincipal || r.Kind == protocol.WithdrawBidBalance
}

func (s *BidState) appendPayment(rec *RequestRecord, e uint64) error {
	if !rec.isPrincipal() {
		return errors.New("invalid principal payment kind")
	}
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

func (s *BidState) reserveRequest(r protocol.HubRequest, rec *RequestRecord, time, e, delay uint64, owner bool) (bool, error) {
	m := s.Members[r.Entity]
	amount := rec.Amount
	if !owner || amount == 0 || rec.Recipient == (Address{}) || time > math.MaxUint64-delay || delay != 0 && s.Ledger.HeapSize >= MaxPendingPrincipal || amount > math.MaxUint64-s.Custody.UnpaidPrincipalGwei || amount > math.MaxUint64-m.PendingGwei {
		return false, nil
	}
	balance, total := &m.ActiveGwei, &s.Custody.BondGwei
	if r.Kind == protocol.WithdrawBidBalance {
		balance, total = &m.BidBalanceGwei, &s.Custody.BidBalanceGwei
	}
	if *balance < amount {
		return false, nil
	}
	if *total < amount {
		return false, errors.New("principal custody underflow")
	}
	*balance -= amount
	*total -= amount
	m.PendingGwei += amount
	s.Custody.UnpaidPrincipalGwei += amount
	s.Members[r.Entity] = m
	if err := s.putMember(r.Entity, m); err != nil {
		return false, err
	}
	rec.MatureAt = time + delay
	if delay != 0 {
		heap.Push(maturityHeap{s}, maturityNode{rec.MatureAt, r.Sequence})
		return true, s.Tree.Err()
	}
	return true, s.appendPayment(rec, e)
}

// BeginNormal isolates the shared height transition and freezes the withdrawals
// to apply after user transactions. Newly matured payments are still in the heap.
func (parent BidState) BeginNormal(e uint64) (BidState, types.Withdrawals, error) {
	next := parent.beginHeight()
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
		m, exists, err := s.loadMember(r.Entity)
		if err != nil {
			return nil, err
		}
		if !exists || !r.isPrincipal() || r.Amount == 0 || m.PendingGwei < r.Amount || s.Custody.UnpaidPrincipalGwei < r.Amount {
			return nil, errors.New("invalid principal payment")
		}
		m.PendingGwei -= r.Amount
		m.Exited = m.settled()
		s.Members[r.Entity] = m
		s.Custody.UnpaidPrincipalGwei -= r.Amount
		if err := s.putMember(r.Entity, m); err != nil {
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
		if !ok || r.Sequence != x.Sequence || r.Status != Reserved || r.MatureAt != x.At {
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
