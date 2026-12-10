package storage

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/metisl2/metis/protocol"

	"github.com/ethereum/go-ethereum/ethdb/memorydb"
)

func TestDeliveryReceiptEncoding(t *testing.T) {
	for _, tc := range []struct {
		name    string
		row     []byte
		invalid bool
	}{
		{"absent", nil, false},
		{"empty judgment", []byte{19, 0, 0, 0, 0, 0, 0, 0}, false},
		{"truncated timestamp", []byte{19}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := memorydb.New()
			defer func() { _ = db.Close() }()
			if tc.row != nil {
				if err := db.Put(deliveryKey(1, 2), tc.row); err != nil {
					t.Fatal(err)
				}
			}
			at, input, err := ReceivedDelivery(db, 1, 2)
			if (err != nil) != tc.invalid {
				t.Fatalf("read: %v", err)
			}
			if !tc.invalid && ((input != nil) != (tc.row != nil) || len(input) != 0 || (tc.row != nil && at != 19)) {
				t.Fatalf("read at %d, input %#v", at, input)
			}
			count := 0
			for obs, err := range DeliveryHistory(db, 1) {
				count++
				if (err != nil) != tc.invalid {
					t.Fatalf("history: %v", err)
				}
				if err == nil && (obs.Round != 2 || obs.At != 19 || obs.Input == nil || len(obs.Input) != 0) {
					t.Fatalf("observation %+v", obs)
				}
			}
			if tc.row == nil && count != 0 || tc.row != nil && count != 1 {
				t.Fatalf("history returned %d entries", count)
			}
		})
	}
}

func TestRetireCircuitActualNotice(t *testing.T) {
	var r protocol.ReplayRecord
	r.Header.Height, r.Open.Height = 1, 1
	r.Selection.AuctionID = common.Hash{7}
	selection, err := r.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	notice := protocol.RecoveryNotice{RecoveryRound: 1, NoticeTime: 50, WindowStart: 52, RevealDeadline: 60, SelectionID: protocol.Hash(selection), AuctionID: protocol.Hash(r.Selection.AuctionID)}
	r.Body.DecisionWindowStart = notice.WindowStart
	t.Run("late preparation cannot close absence judgment", func(t *testing.T) {
		db := memorydb.New()
		defer func() { _ = db.Close() }()
		recovery := protocol.DeliveryRecovery{RecoveryRound: 1, Notice: &protocol.SignedRecoveryNotice{Notice: notice, OriginalHeightValidatorSignature: []byte{1}}}
		if _, err := BeginCircuit(db, r.Open.Height, r.Selection.AuctionID, selection, recovery, notice.NoticeTime); err != nil {
			t.Fatal(err)
		}
		if err := StorePreparedDelivery(db, r.Open.Height, notice.RevealDeadline+1, []byte{1}); err != nil {
			t.Fatal(err)
		}
		absent := r
		absent.Header.Kind = uint8(protocol.NoReveal)
		if err := stageCircuitDuties(db, nil, &absent); err != nil {
			t.Fatal("incomplete service conflicted with authenticated final absence", err)
		}
		rows := db.NewBatch()
		defer rows.Close()
		if err := stageCircuitDuties(db, rows, &absent); err == nil {
			t.Fatal("retired unsigned absence judgment")
		}
	})

	for _, tc := range []struct {
		name                      string
		wrongStart, wrongJudgment bool
	}{
		{"matching notice", false, false},
		{"conflicting start notice", true, false},
		{"conflicting judgment notice", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := memorydb.New()
			defer func() { _ = db.Close() }()
			recovery := func(conflict bool) protocol.DeliveryRecovery {
				n := notice
				if conflict {
					n.WindowStart++
				}
				return protocol.DeliveryRecovery{RecoveryRound: n.RecoveryRound, Notice: &protocol.SignedRecoveryNotice{Notice: n, OriginalHeightValidatorSignature: []byte{1}}}
			}
			if _, err := BeginCircuit(db, r.Open.Height, r.Selection.AuctionID, selection, recovery(tc.wrongStart), notice.NoticeTime); err != nil {
				t.Fatal(err)
			}
			judgment := protocol.CircuitJudgment{Auction: r.Selection.AuctionID, Selection: selection, Recovery: recovery(tc.wrongJudgment)}
			if err := CloseCircuit(db, r.Open.Height, &judgment, 60); err != nil {
				t.Fatal(err)
			}
			b := db.NewBatch()
			defer b.Close()
			if err := stageCircuitDuties(db, b, &r); err != nil {
				if !tc.wrongStart && !tc.wrongJudgment {
					t.Fatal(err)
				}
			} else if tc.wrongStart || tc.wrongJudgment {
				t.Fatal("retired a circuit with a conflicting notice")
			}
		})
	}
}
