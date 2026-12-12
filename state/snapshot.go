package state

import (
	"bytes"
	"errors"
	"math"

	"github.com/holiman/uint256"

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
			if n.namespace != 0 && (namespace == 0 || n.namespace == namespace) {
				var data []byte
				if n.value != nil {
					data = n.value.bytes()
				} else {
					data = bytes.Clone(n.data)
				}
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
	// A snapshot replaces all dynamic leaves, including claims inherited at Genesis.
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
		case uint16(ValidatorBidClaimable), uint16(SequencerRewardClaimable):
			if len(row.Data) != rewardValueBytes {
				return errors.New("invalid snapshot reward size")
			}
			v, err := decodeReward(row.Data)
			if err != nil {
				return err
			}
			changes = append(changes, change{path: row.Path, kind: Kind(row.Namespace), value: &v})
			continue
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
		if !ok || r.Sequence != seq {
			return errors.New("missing snapshot request")
		}
		isKey := (protocol.HubRequest{Kind: r.Kind}).KeyRequest()
		if (r.PendingSinceH|r.ExpiresAtH != 0 || r.Status == PendingKey || r.Status == Cancelled || r.Status == Expired) &&
			(!isKey || !r.hasKeyDeadline()) {
			return errors.New("invalid snapshot request deadline")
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
	if err := s.checkReservedBalances(pending, rows); err != nil {
		return err
	}
	return s.checkPaymentQueue(pending)
}

func (s *BidState) checkReservedBalances(pending map[uint64]RequestRecord, rows []LedgerLeaf) error {
	principal := make(map[uint64]uint64)
	rewards := make(map[digest]uint256.Int)
	var unpaid uint64
	for _, r := range pending {
		switch r.Kind {
		case protocol.WithdrawPrincipal:
			if _, ok := s.Members[r.Entity]; !ok || r.Amount > math.MaxUint64-unpaid {
				return errors.New("invalid snapshot principal reservation")
			}
			principal[r.Entity] += r.Amount
			unpaid += r.Amount
		case protocol.ClaimReward, protocol.ClaimBid:
			p, err := r.rewardKey().Path(s.Tree.network)
			if err != nil {
				return err
			}
			v := rewards[p]
			v.AddUint64(&v, r.Amount)
			rewards[p] = v
		default:
			return errors.New("invalid snapshot payment request kind")
		}
	}
	if unpaid != s.Custody.UnpaidPrincipalGwei {
		return errors.New("snapshot payment totals mismatch")
	}
	for index, m := range s.Members {
		if principal[index] != m.PendingGwei {
			return errors.New("snapshot pending member principal mismatch")
		}
	}
	for _, row := range rows {
		switch row.Namespace {
		case uint16(ValidatorBidClaimable), uint16(SequencerRewardClaimable):
		default:
			continue
		}
		want := rewards[row.Path]
		if !s.Tree.leafAt(row.Path).value.Reserved.Eq(&want) {
			return errors.New("snapshot reserved reward mismatch")
		}
		delete(rewards, row.Path)
	}
	if len(rewards) != 0 {
		return errors.New("missing reserved snapshot reward")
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
		if r, ok := pending[node.Sequence]; !ok || r.Kind != protocol.WithdrawPrincipal || r.MatureAt != node.At || r.EnqueueE != 0 || i > 0 && h.Less(i, (i-1)/2) {
			return errors.New("invalid snapshot maturity heap")
		}
		delete(pending, node.Sequence)
	}
	if len(pending) != 0 {
		return errors.New("unreachable snapshot payment")
	}
	return s.Tree.Err()
}
