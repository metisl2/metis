package storage

import (
	"encoding/binary"
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/metisl2/metis/protocol"
)

func TestBidJournalLifecycle(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	auction := protocol.AuctionBuild{Open: protocol.Open{Height: 2, Attempt: 2, Parent: protocol.Head{H: 1}, MaxCandidateBytes: protocol.MaxCandidateBytes}}
	record := protocol.Record{Open: auction.Open, Header: protocol.ResultHeader{Height: 2, Kind: uint8(protocol.NoReveal)}}
	record.Winner.Descriptor = protocol.DescribeObject(protocol.CandidateObject, protocol.NativeSSZ, []byte{1})
	id, err := record.Open.AuctionID()
	if err != nil {
		t.Fatal(err)
	}
	record.Winner.Bid.AuctionID = id
	record.Winner.Bid.Payload = protocol.PayloadCommitment(protocol.Hash(id), record.Winner.Descriptor, nil)
	record.Header.BodyRoot, err = record.BodyRoot()
	if err != nil {
		t.Fatal(err)
	}
	r, err := record.NativeReplay()
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []uint64{1, 2} {
		o := auction.Open
		o.Attempt = attempt
		id, err := o.AuctionID()
		if err != nil {
			t.Fatal(err)
		}
		j := BidJournal{Version: bidJournalVersion, AuctionID: id}
		if err := StoreBidReceipts(db, 2, attempt, j, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := HasSigningResponsibility(db, 2); err != nil || !ok {
		t.Fatal("metadata omitted", err)
	}
	for _, head := range []uint64{0, 1} {
		if err := CheckJournalTip(db, head); err == nil {
			t.Fatal("missed unbound journal", head)
		}
	}
	// A later replay alone cannot retire a damaged receipt. Only a locally
	// closed attempt can discard it, and the active one must still decode.
	old := binary.BigEndian.AppendUint64(auctionKey(bidReceiptPrefix, 2, 1), 0)
	if err := db.Put(old, []byte{0}); err != nil {
		t.Fatal(err)
	}
	if err := StageRetiredDuties(db, nil, &r, nil, nil); err == nil {
		t.Fatal("discarded receipt without local closure")
	}
	if err := AdvanceAttempt(db, 2, 2, false); err != nil {
		t.Fatal(err)
	}
	current := binary.BigEndian.AppendUint64(auctionKey(bidReceiptPrefix, 2, 2), 0)
	if err := db.Put(current, []byte{0}); err != nil {
		t.Fatal(err)
	}
	if err := StageRetiredDuties(db, nil, &r, nil, nil); err == nil {
		t.Fatal("discarded corrupt active receipt")
	}
	if err := db.Delete(current); err != nil {
		t.Fatal(err)
	}
	batch := db.NewBatch()
	defer batch.Close()
	if err := StageRetiredDuties(db, batch, &r, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := batch.Write(); err != nil {
		t.Fatal(err)
	}
	if ok, err := HasSigningResponsibility(db, 2); err != nil || ok {
		t.Fatal("retired metadata retained", err)
	}
	if err := CheckJournalTip(db, 0); err != nil {
		t.Fatal(err)
	}
}

func TestOrphanSigningSlot(t *testing.T) {
	for _, purpose := range []protocol.SigningPurpose{protocol.OpenSigning, protocol.BidSigning, protocol.SelectionSigning, protocol.ResultSigning, protocol.NoticeSigning} {
		t.Run(purpose.String(), func(t *testing.T) {
			db := rawdb.NewMemoryDatabase()
			defer func() { _ = db.Close() }()
			slot := NewSigningSlot(purpose, 1)
			switch purpose {
			case protocol.OpenSigning:
				slot = NewSigningSlot(purpose, 1, protocol.FirstAttempt)
			case protocol.BidSigning:
				// An earlier valid quote must not cover a different amount.
				prior := NewSigningSlot(purpose, 1, protocol.FirstAttempt, 9)
				if _, err := prior.Reserve(db, common.Hash{}, common.Hash{2}, []byte{9}, nil, false, nil); err != nil {
					t.Fatal(err)
				}
				slot = NewSigningSlot(purpose, 1, protocol.FirstAttempt, 10)
			case protocol.NoticeSigning:
				slot = NewSigningSlot(purpose, 1, 1)
			}
			if err := slot.StoreSignature(db, protocol.NativeSignature{1}); err != nil {
				t.Fatal(err)
			}
			if purpose == protocol.BidSigning {
				var scanErr error
				for _, err := range BidIntentQuotes(db, 1, protocol.FirstAttempt) {
					scanErr = err
				}
				if !errors.Is(scanErr, ErrConflictingSigningIntent) {
					t.Error("quote scan missed orphan Bid", scanErr)
				}
			}
			if purpose == protocol.NoticeSigning {
				if _, err := LatestNoticeRound(db, 1); !errors.Is(err, ErrConflictingSigningIntent) {
					t.Error("round scan missed orphan Notice", err)
				}
			}
			if _, _, err := slot.ReadIntent(db); !errors.Is(err, ErrConflictingSigningIntent) {
				t.Fatal("missed orphan signature", err)
			}
			if fresh, err := slot.Reserve(db, common.Hash{}, common.Hash{1}, []byte{1}, nil, false, nil); fresh || !errors.Is(err, ErrConflictingSigningIntent) {
				t.Fatal("accepted replacement", err)
			}
			if exists, err := db.Has(slot.intentKey()); err != nil || exists {
				t.Fatal("replaced missing intent", err)
			}
		})
	}
}
