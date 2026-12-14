package storage

import (
	"encoding/binary"
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"

	"github.com/metisl2/metis/protocol"
)

func TestBidJournalLifecycle(t *testing.T) {
	db := rawdb.NewMemoryDatabase()
	defer func() { _ = db.Close() }()
	var r protocol.ReplayRecord
	r.Header.Height = 2
	r.Open = protocol.Open{Height: 2, Attempt: 2}
	for _, attempt := range []uint64{1, 2} {
		o := r.Open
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
