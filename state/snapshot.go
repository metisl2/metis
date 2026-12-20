package state

import (
	"bytes"
	"errors"
	"math"

	"github.com/metisl2/metis/protocol"
)

// LedgerLeaf identifies a dynamic value outside the Genesis and bounded role tables.
type LedgerLeaf struct {
	Path      protocol.Hash
	Namespace uint16
	Data      []byte
}

func (t *Tree) LedgerLeaves() []LedgerLeaf {
	return t.ledgerLeaves(0)
}

func (t *Tree) ledgerLeaves(namespace uint16) []LedgerLeaf {
	var rows []LedgerLeaf
	var walk func(*node, digest, int)
	walk = func(n *node, path digest, d int) {
		if n == nil {
			return
		}
		if d == depth {
			if n.namespace != 0 && !MemberNamespace(n.namespace) && (namespace == 0 || n.namespace == namespace) {
				data := bytes.Clone(n.data)
				rows = append(rows, LedgerLeaf{path, n.namespace, data})
			}
			return
		}
		walk(n.children[0], path, d+1)
		path[d/8] |= 1 << uint(7-d%8)
		walk(n.children[1], path, d+1)
	}
	walk(t.root, digest{}, 0)
	return rows
}

// RegisteredKeyRecords returns the commitments retained for historical roles.
func (s *BidState) RegisteredKeyRecords() ([]protocol.KeyRecord, error) {
	var keys []protocol.KeyRecord
	for _, row := range s.Tree.ledgerLeaves(KeyRecordNamespace) {
		var key protocol.KeyRecord
		if err := protocol.UnmarshalSSZ(&key, row.Data); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}

func ledgerValueRoot[T any](data []byte) (digest, error) {
	var v T
	if err := nativeCodec.UnmarshalSSZ(&v, data); err != nil {
		return digest{}, err
	}
	return nativeCodec.HashTreeRoot(&v)
}

// RestoreLedger completes the tree containing the configuration, members and
// source, then verifies the finalized root and its outstanding payments.
func (s *BidState) RestoreLedger(rows []LedgerLeaf, finalized ConsensusStateRoot) error {
	candidate := *s
	t := &candidate.Tree
	// A snapshot replaces all dynamic leaves.
	var removals []change
	for _, leaf := range t.LedgerLeaves() {
		removals = append(removals, change{path: leaf.Path})
	}
	t.root = t.write(t.root, removals, 0)
	changes := make([]change, 0, len(rows))
	for i, row := range rows {
		if i > 0 && bytes.Compare(rows[i-1].Path[:], row.Path[:]) >= 0 {
			return errors.New("snapshot ledger paths out of order")
		}
		var root digest
		var err error
		switch row.Namespace {
		case KeyRecordNamespace:
			root, err = ledgerValueRoot[protocol.KeyRecord](row.Data)
		case PendingKeyNamespace:
			root, err = ledgerValueRoot[PendingKeyRecord](row.Data)
		case PendingKeySequencesNamespace:
			root, err = ledgerValueRoot[PendingKeySequences](row.Data)
		case RequestRecordNamespace:
			root, err = ledgerValueRoot[RequestRecord](row.Data)
		case HeapNodeNamespace:
			root, err = ledgerValueRoot[maturityNode](row.Data)
		case PaymentItemNamespace, PendingCreationByApplicantNamespace, PendingRotationBySequencerNamespace, PendingValidatorKeyNamespace, PendingKeyCountNamespace:
			root, err = ledgerValueRoot[uint64](row.Data)
		default:
			return errors.New("unknown snapshot ledger namespace")
		}
		if err != nil {
			return err
		}
		h := hash(leafDomain, row.Path[:], le16(row.Namespace), le16(1), root[:])
		changes = append(changes, change{path: row.Path, typed: &node{hash: h, data: bytes.Clone(row.Data), namespace: row.Namespace}})
	}
	t.root = t.write(t.root, changes, 0)
	if t.Root() != finalized {
		return errors.New("snapshot consensus root mismatch")
	}
	if err := candidate.checkSnapshotLedger(rows); err != nil {
		return err
	}
	s.Tree = candidate.Tree
	return nil
}

// AuditLedger returns the authenticated ledger rows after checking that every
// pending key and payment is reachable through its indexes.
func (s *BidState) AuditLedger() ([]LedgerLeaf, error) {
	rows := s.Tree.LedgerLeaves()
	if err := s.checkSnapshotLedger(rows); err != nil {
		return nil, err
	}
	return rows, nil
}

// checkSnapshotLedger verifies that each unpaid request has exactly one place
// in the queue or maturity heap, and each pending key has exactly one index.
func (s *BidState) checkSnapshotLedger(rows []LedgerLeaf) error {
	var requests, queued, heaped, keyRequests, keyIndexes, keyCounts, keyLists uint64
	for _, row := range rows {
		switch row.Namespace {
		case RequestRecordNamespace:
			requests++
		case PendingKeyNamespace:
			keyRequests++
		case PendingCreationByApplicantNamespace, PendingRotationBySequencerNamespace, PendingValidatorKeyNamespace:
			keyIndexes++
		case PendingKeyCountNamespace:
			keyCounts++
		case PendingKeySequencesNamespace:
			keyLists++
		case PaymentItemNamespace:
			queued++
		case HeapNodeNamespace:
			heaped++
		}
	}
	meta := s.Ledger.Meta
	if requests != s.ConsumedSequence || meta.Head > meta.Tail || meta.NextIndex != meta.Head || meta.Tail-meta.Head != queued || s.Ledger.HeapSize != heaped || heaped > MaxPendingPrincipal {
		return errors.New("inconsistent snapshot ledger counts")
	}
	sequences, count, err := s.pendingKeySequences()
	if err != nil {
		return err
	}
	if count != keyRequests || count != keyIndexes || keyCounts != 1 || keyLists != 1 {
		return errors.New("inconsistent snapshot pending key counts")
	}

	pending := make(map[uint64]RequestRecord)
	var paid uint64
	var keyPosition uint64
	for seq := uint64(1); seq <= requests; seq++ {
		r, ok := s.Request(seq)
		if !ok || r.Sequence != seq || !protocol.ValidRequestKind(r.Kind) {
			return errors.New("missing snapshot request")
		}
		if err := r.checkSnapshotKind(); err != nil {
			return err
		}
		switch r.Status {
		case PendingKey:
			if _, err := s.PendingKeyRequest(seq); err != nil {
				return err
			}
			if keyPosition >= count || sequences[keyPosition] != seq {
				return errors.New("inconsistent snapshot pending key index")
			}
			keyPosition++
		case Rejected, Accepted, Cancelled, Expired:
		case Paid:
			paid++
		case Reserved:
			pending[seq] = r
		default:
			return errors.New("invalid snapshot request status")
		}
	}
	if keyPosition != count {
		return errors.New("snapshot contains unindexed pending key requests")
	}
	if paid != meta.Head {
		return errors.New("snapshot payment totals mismatch")
	}
	if err := s.checkReservedBalances(pending); err != nil {
		return err
	}
	return s.checkPaymentQueue(pending)
}

func (r RequestRecord) checkSnapshotKind() error {
	if !r.ValidRejection() {
		return errors.New("invalid request rejection reason")
	}
	if (r.PendingSinceH|r.ExpiresAtH != 0 || r.Status == PendingKey || r.Status == Cancelled || r.Status == Expired) &&
		(!(protocol.HubRequest{Kind: r.Kind}).KeyRequest() || !r.hasKeyDeadline()) {
		return errors.New("invalid snapshot request deadline")
	}
	if (r.Status == Reserved || r.Status == Paid) && !r.isPrincipal() {
		return errors.New("invalid snapshot payment request kind")
	}
	return nil
}

func (s *BidState) checkReservedBalances(pending map[uint64]RequestRecord) error {
	principal := make(map[uint64]uint64)
	var unpaid uint64
	for _, r := range pending {
		if _, ok := s.Members[r.Entity]; !ok || r.Amount > math.MaxUint64-unpaid {
			return errors.New("invalid snapshot principal reservation")
		}
		principal[r.Entity] += r.Amount
		unpaid += r.Amount
	}
	if unpaid != s.Custody.UnpaidPrincipalGwei {
		return errors.New("snapshot payment totals mismatch")
	}
	for index, m := range s.Members {
		if principal[index] != m.PendingGwei {
			return errors.New("snapshot pending member principal mismatch")
		}
	}
	return nil
}

func (s *BidState) checkPaymentQueue(pending map[uint64]RequestRecord) error {
	meta := s.Ledger.Meta
	for i := meta.Head; i < meta.Tail; i++ {
		seq := readItem[uint64](&s.Tree, PaymentItemNamespace, i)
		if r, ok := pending[seq]; !ok || r.EnqueueE == 0 || r.QueuePosition != i {
			return errors.New("invalid snapshot FIFO request")
		}
		delete(pending, seq)
	}
	h := maturityHeap{s}
	for i := 0; i < h.Len(); i++ {
		node := h.node(i)
		if r, ok := pending[node.Sequence]; !ok || r.MatureAt != node.At || r.EnqueueE != 0 || i > 0 && h.Less(i, (i-1)/2) {
			return errors.New("invalid snapshot maturity heap")
		}
		delete(pending, node.Sequence)
	}
	if len(pending) != 0 {
		return errors.New("unreachable snapshot payment")
	}
	return s.Tree.Err()
}
func MemberNamespace(ns uint16) bool {
	switch ns {
	case SequencerByKeyNamespace, IdentityNamespace, SequencerBondNamespace, DisciplineNamespace, NominationNamespace:
		return true
	}
	return false
}

// RestoreMembers replaces the genesis reverse index before installing the snapshot.
// A rotated genesis key may have been reassigned to a different member.
func (s *BidState) RestoreMembers(members []Member) error {
	if (len(members) != 0) != s.HasSequencerIndex || len(members) > 0 && uint64(len(members))-1 != s.LastSequencerIndex {
		return errors.New("incomplete permanent member history")
	}
	for _, m := range s.Members {
		s.Tree.removeTyped(SequencerByKeyNamespace, m.Key.KeyID[:])
	}
	s.Members = make(map[uint64]Member, len(members))
	for i, m := range members {
		s.Members[uint64(i)] = m
	}
	return s.RestoreCommitments()
}

// AuditMembers is a full-history check for snapshot export and restore only.
func (s *BidState) AuditMembers() error {
	var active, bids uint64
	for i, m := range s.Members {
		if m.ActiveGwei > math.MaxUint64-active || m.BidBalanceGwei > math.MaxUint64-bids {
			return errors.New("snapshot principal overflow")
		}
		active += m.ActiveGwei
		bids += m.BidBalanceGwei
		index, ok := readLedgerValue[uint64](&s.Tree, SequencerByKeyNamespace, m.Key.KeyID[:])
		if !ok || index != i || m.Key.KeyID == s.ValidatorKey.KeyID {
			return errors.New("snapshot member key collision")
		}
		if (m.RequestSequence == 0) != (m.Nominee == (Address{})) || m.Exiting && m.RequestSequence != 0 {
			return errors.New("invalid snapshot nomination")
		}
		if m.RequestSequence != 0 {
			r, ok := s.Request(m.RequestSequence)
			if !ok || r.Kind != protocol.NominateOwner || r.Status != Accepted || r.Recipient != m.Nominee || r.Entity != i || r.Applicant != m.Owner {
				return errors.New("invalid snapshot nomination request")
			}
		}
	}
	if active != s.Custody.BondGwei || bids != s.Custody.BidBalanceGwei {
		return errors.New("snapshot member totals mismatch")
	}
	return s.Tree.Err()
}
