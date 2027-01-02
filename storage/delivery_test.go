package storage

import (
	"bytes"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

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
		{"empty judgment", encodeDelivery(19, localAbsence, nil), false},
		{"timestamp only", []byte{19, 0, 0, 0, 0, 0, 0, 0}, true},
		{"truncated payload", encodeDelivery(19, candidateReceipt, []byte{1, 2})[:receiptHeaderBytes+1], true},
		{"empty candidate", encodeDelivery(19, candidateReceipt, nil), true},
		{"absence with payload", encodeDelivery(19, circuitAbsence, []byte{1}), true},
		{"unknown kind", encodeDelivery(19, 99, nil), true},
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
			if (err != nil) != tc.invalid || errors.Is(err, ErrConflictingSigningIntent) != tc.invalid {
				t.Fatalf("read: %v", err)
			}
			if !tc.invalid && ((input != nil) != (tc.row != nil) || len(input) != 0 || (tc.row != nil && at != 19)) {
				t.Fatalf("read at %d, input %#v", at, input)
			}
			count := 0
			for obs, err := range DeliveryHistory(db, 1) {
				count++
				if (err != nil) != tc.invalid || errors.Is(err, ErrConflictingSigningIntent) != tc.invalid {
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

type unavailableReceipt struct {
	*memorydb.Database
	err error
}

func (r unavailableReceipt) Get([]byte) ([]byte, error) { return nil, r.err }

func TestDeliveryReadRetry(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		db := memorydb.New()
		defer func() { _ = db.Close() }()
		key := deliveryKey(1, 2)
		read := func(db ethdb.KeyValueReader) (uint64, []byte, error) {
			return ReceivedDelivery(db, 1, 2)
		}
		if prepared {
			key = preparedKey(1)
			read = func(db ethdb.KeyValueReader) (uint64, []byte, error) {
				return PreparedDelivery(db, 1)
			}
		}
		if err := db.Put(key, []byte{19}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := read(db); !errors.Is(err, ErrConflictingSigningIntent) {
			t.Fatalf("truncated delivery prepared=%t: %v", prepared, err)
		}
		var err error
		if prepared {
			err = StorePreparedDelivery(db, 1, 19, []byte{7})
		} else {
			err = db.Put(key, encodeDelivery(19, candidateReceipt, []byte{7}))
		}
		if err != nil {
			t.Fatal(err)
		}
		outage := errors.New("read interrupted")
		if _, _, err := read(unavailableReceipt{db, outage}); !errors.Is(err, outage) || errors.Is(err, ErrConflictingSigningIntent) {
			t.Fatalf("interrupted read prepared=%t: %v", prepared, err)
		}
		if at, raw, err := read(db); err != nil || at != 19 || len(raw) != 1 || raw[0] != 7 {
			t.Fatalf("retry failed prepared=%t: %v", prepared, err)
		}
	}
}

func TestRetireCircuitActualNotice(t *testing.T) {
	var r protocol.ReplayRecord
	var auction protocol.AuctionBuild
	r.Header.Height, auction.Open.Height = 1, 1
	auction.Selection.AuctionID = common.Hash{7}
	selection, err := auction.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	notice := protocol.RecoveryNotice{RecoveryRound: 1, NoticeTime: 50, WindowStart: 52, RevealDeadline: 60, SelectionID: protocol.Hash(selection), AuctionID: protocol.Hash(auction.Selection.AuctionID)}
	auction.Decision.DecisionWindowStart = notice.WindowStart
	body, bodyErr := auction.Body(r.DAGasPrice)
	if bodyErr != nil {
		t.Fatal(bodyErr)
	}
	r.ResultBody = body
	t.Run("late preparation cannot close absence judgment", func(t *testing.T) {
		db := memorydb.New()
		defer func() { _ = db.Close() }()
		recovery := protocol.DeliveryRecovery{RecoveryRound: 1, Notice: &protocol.SignedRecoveryNotice{Notice: notice, OriginalHeightValidatorSignature: []byte{1}}}
		if _, err := BeginCircuit(db, auction.Open.Height, auction.Selection.AuctionID, selection, recovery, notice.NoticeTime); err != nil {
			t.Fatal(err)
		}
		if err := StorePreparedDelivery(db, auction.Open.Height, notice.RevealDeadline+1, []byte{1}); err != nil {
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
			if _, err := BeginCircuit(db, auction.Open.Height, auction.Selection.AuctionID, selection, recovery(tc.wrongStart), notice.NoticeTime); err != nil {
				t.Fatal(err)
			}
			judgment := protocol.CircuitJudgment{Auction: auction.Selection.AuctionID, Selection: selection, Recovery: recovery(tc.wrongJudgment)}
			if err := CloseCircuit(db, auction.Open.Height, &judgment, 60); err != nil {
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

func TestCircuitAbsenceEvidence(t *testing.T) {
	db := memorydb.New()
	defer func() { _ = db.Close() }()
	var r protocol.ReplayRecord
	var auction protocol.AuctionBuild
	auction.Open.Height = 1
	auction.Selection.SignedTime = 10
	selection, err := auction.Selection.SelectionID()
	if err != nil {
		t.Fatal(err)
	}
	recovery := protocol.DeliveryRecovery{}
	if _, err := BeginCircuit(db, 1, auction.Selection.AuctionID, selection, recovery, 10); err != nil {
		t.Fatal(err)
	}
	body, bodyErr := auction.Body(r.DAGasPrice)
	if bodyErr != nil {
		t.Fatal(bodyErr)
	}
	r.ResultBody = body
	obs := DeliveryObservation{At: 13}
	if err := obs.CheckAbsence(db, &r, recovery, 12); !errors.Is(err, ErrConflictingSigningIntent) {
		t.Fatal("retagged Direct receipt accepted as local absence", err)
	}
	facts := protocol.CircuitJudgment{Auction: auction.Selection.AuctionID, Selection: selection}
	if err := CloseCircuit(db, 1, &facts, 13); err != nil {
		t.Fatal(err)
	}
	outage := errors.New("read interrupted")
	if _, err := ReadCircuitJudgment(unavailableReceipt{db, outage}, 1, 0); !errors.Is(err, outage) || errors.Is(err, ErrConflictingSigningIntent) {
		t.Fatal("transient judgment read classified as corruption", err)
	}
	if err := db.Put(append([]byte(circuitJudgmentPrefix), deliveryKey(1, 0)...), []byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadCircuitJudgment(db, 1, 0); !errors.Is(err, ErrConflictingSigningIntent) {
		t.Fatal("malformed Direct judgment", err)
	}
}

func TestCircuitReceiptPair(t *testing.T) {
	for _, missing := range []string{"receipt", "judgment"} {
		t.Run(missing, func(t *testing.T) {
			db := memorydb.New()
			defer func() { _ = db.Close() }()
			facts := protocol.CircuitJudgment{Auction: common.Hash{1}, Selection: common.Hash{2}}
			if err := CloseCircuit(db, 1, &facts, 12); err != nil {
				t.Fatal(err)
			}
			receipt := deliveryKey(1, 0)
			judgment := append([]byte(circuitJudgmentPrefix), receipt...)
			lost, retained := receipt, judgment
			if missing == "judgment" {
				lost, retained = judgment, receipt
			}
			original, err := db.Get(retained)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Delete(lost); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ReceivedDelivery(db, 1, 0); !errors.Is(err, ErrConflictingSigningIntent) {
				t.Fatal("accepted incomplete pair", err)
			}
			var scanErr error
			for _, err := range DeliveryHistory(db, 1) {
				scanErr = err
				break
			}
			if !errors.Is(scanErr, ErrConflictingSigningIntent) {
				t.Fatal("scan missed incomplete pair", scanErr)
			}
			if err := StoreReceivedDelivery(db, 1, 0, 12, []byte{1}); !errors.Is(err, ErrConflictingSigningIntent) {
				t.Fatal("replaced judgment", err)
			}
			if err := CloseCircuit(db, 1, &facts, 12); !errors.Is(err, ErrConflictingSigningIntent) {
				t.Fatal("recreated missing half", err)
			}
			if got, err := db.Get(retained); err != nil || !bytes.Equal(got, original) {
				t.Fatal("lost surviving evidence", err)
			}
			if exists, err := db.Has(lost); err != nil || exists {
				t.Fatal("recreated lost record", err)
			}
		})
	}
}
