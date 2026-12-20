package state

import (
	"strings"
	"testing"

	"github.com/metisl2/metis/protocol"
)

func TestSnapshotPaymentConsistency(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		edit         func(*BidState) error
	}{
		{"valid", "", func(*BidState) error { return nil }},
		{"unallocated target rejected", "", func(s *BidState) error {
			s.ConsumedSequence++
			r := RequestRecord{Sequence: 4, Entity: 999, Kind: protocol.TopUp, Status: Rejected}
			return storeItem(&s.Tree, RequestRecordNamespace, 4, &r)
		}},
		{"missing key rejection", "invalid request rejection reason", func(s *BidState) error {
			s.ConsumedSequence++
			r := RequestRecord{Sequence: 4, Kind: protocol.CreateSequencer, Status: Rejected}
			return storeItem(&s.Tree, RequestRecordNamespace, 4, &r)
		}},
		{"non-key rejection reason", "invalid request rejection reason", func(s *BidState) error {
			s.ConsumedSequence++
			r := RequestRecord{Sequence: 4, Kind: protocol.TopUp, Status: Rejected, RejectionReason: KeyInUse}
			return storeItem(&s.Tree, RequestRecordNamespace, 4, &r)
		}},
		{"unknown rejection reason", "invalid request rejection reason", func(s *BidState) error {
			s.ConsumedSequence++
			r := RequestRecord{Sequence: 4, Kind: protocol.CreateSequencer, Status: Rejected, RejectionReason: 255}
			return storeItem(&s.Tree, RequestRecordNamespace, 4, &r)
		}},
		{"invalid paid kind", "invalid snapshot payment request kind", func(s *BidState) error {
			s.ConsumedSequence++
			r := RequestRecord{Sequence: 4, Entity: 1, Kind: protocol.FundRewards, Status: Paid}
			return storeItem(&s.Tree, RequestRecordNamespace, 4, &r)
		}},
		{"duplicate FIFO reference", "FIFO request", func(s *BidState) error {
			s.Ledger.Meta.Tail++
			seq := uint64(1)
			return storeItem(&s.Tree, PaymentItemNamespace, 1, &seq)
		}},
		{"wrong FIFO position", "FIFO request", func(s *BidState) error {
			r, _ := s.Request(1)
			r.QueuePosition++
			return storeItem(&s.Tree, RequestRecordNamespace, 1, &r)
		}},
		{"inverted heap", "maturity heap", func(s *BidState) error {
			maturityHeap{s}.Swap(0, 1)
			return s.Tree.Err()
		}},
		{"orphan reservation", "unreachable snapshot payment", func(s *BidState) error {
			s.Ledger.Meta.Tail = 0
			s.Tree.removeTyped(PaymentItemNamespace, indexKey(0))
			return nil
		}},
		{"wrong unpaid principal", "payment totals", func(s *BidState) error {
			s.Custody.UnpaidPrincipalGwei--
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := BidState{Tree: *New(protocol.NetworkInstanceID{}), Members: map[uint64]Member{1: {PendingGwei: 3}}}
			if err := s.storePendingKeySequences(PendingKeySequences{}, 0); err != nil {
				t.Fatal(err)
			}
			s.Custody.UnpaidPrincipalGwei = 3
			s.ConsumedSequence = 3
			s.Ledger.HeapSize = 2
			s.Ledger.Meta.Tail = 1
			for seq := uint64(1); seq <= 3; seq++ {
				r := RequestRecord{Sequence: seq, Entity: 1, Amount: 1, Kind: protocol.WithdrawPrincipal, Status: Reserved, MatureAt: seq}
				if seq == 1 {
					r.EnqueueE = 1
					if err := storeItem(&s.Tree, PaymentItemNamespace, 0, &seq); err != nil {
						t.Fatal(err)
					}
				} else if err := storeItem(&s.Tree, HeapNodeNamespace, seq-2, &maturityNode{seq, seq}); err != nil {
					t.Fatal(err)
				}
				if err := storeItem(&s.Tree, RequestRecordNamespace, seq, &r); err != nil {
					t.Fatal(err)
				}
			}
			if err := tc.edit(&s); err != nil {
				t.Fatal(err)
			}
			rows, root := s.Tree.LedgerLeaves(), s.Tree.Root()
			if tc.name == "valid" {
				export := s.Tree.LedgerLeaves()
				export[0].Data[0] ^= 1
			}
			s.Tree = *New(protocol.NetworkInstanceID{})
			must(t, storeItem(&s.Tree, PaymentItemNamespace, 9, new(uint64(7))))
			before := s.Tree.Root()
			err := s.RestoreLedger(rows, root)
			if err != nil && s.Tree.Root() != before {
				t.Fatal("failed restore changed the working tree")
			}
			if tc.reason == "" && err != nil || tc.reason != "" && (err == nil || !strings.Contains(err.Error(), tc.reason)) {
				t.Fatalf("expected %q, got %v", tc.reason, err)
			}
		})
	}
}
