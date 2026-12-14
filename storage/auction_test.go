package storage

import (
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
