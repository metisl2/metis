package storage

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

const bidReceiptPrefix = "bids/"
const proposalWorkPrefix = "bid-work/"

const bidJournalPrefix = "bid-journal/"
const bidJournalVersion = 1

const (
	IntakeNotStarted uint8 = iota
	IntakePending
	IntakeComplete
)

// BidJournal is local to a signed Open. Its total detects a missing suffix
// even if every counter for the missing members was also lost.
type BidJournal struct {
	Version   uint8
	AuctionID common.Hash
	Total     uint64
	Intake    uint8
}

func auctionKey(namespace string, height, attempt uint64) []byte {
	key := binary.BigEndian.AppendUint64([]byte(namespace), height)
	return binary.BigEndian.AppendUint64(key, attempt)
}

func (j BidJournal) stage(b ethdb.Batch, height, attempt uint64) error {
	data, err := protocol.MarshalSSZ(&j)
	if err != nil {
		return err
	}
	return b.Put(auctionKey(bidJournalPrefix, height, attempt), data)
}

func stageNewBidJournal(db ethdb.KeyValueReader, b ethdb.Batch, body []byte) error {
	var o protocol.Open
	if err := protocol.UnmarshalSSZ(&o, body); err != nil {
		return err
	}
	exists, err := db.Has(auctionKey(bidJournalPrefix, o.Height, o.Attempt))
	if err != nil {
		return err
	}
	if exists {
		return errors.Join(ErrConflictingSigningIntent, errors.New("bid journal without Open intent"))
	}
	id, err := o.AuctionID()
	if err != nil {
		return err
	}
	j := BidJournal{Version: bidJournalVersion, AuctionID: id}
	return j.stage(b, o.Height, o.Attempt)
}

var ErrInterruptedBidIntake = errors.New("interrupted bid intake")

// CheckUnsignedOpen reports completed intake only before a Selection exists. A journal and
// its Open intent are created together, before any bid can be received.
func CheckUnsignedOpen(db ethdb.KeyValueReader, height, attempt uint64, saved *protocol.Open) (bool, error) {
	if saved == nil {
		exists, err := db.Has(auctionKey(bidJournalPrefix, height, attempt))
		if err != nil {
			return false, err
		}
		if exists {
			return false, ErrConflictingSigningIntent
		}
		return false, nil
	}
	j, err := ReadBidJournal(db, *saved)
	if err != nil {
		return false, err
	}
	if j.Intake == IntakePending {
		return false, ErrInterruptedBidIntake
	}
	return j.Intake == IntakeComplete, nil
}

func ReadBidJournal(db ethdb.KeyValueReader, o protocol.Open) (BidJournal, error) {
	var j BidJournal
	raw, err := readOptional(db, auctionKey(bidJournalPrefix, o.Height, o.Attempt))
	if err != nil {
		return j, err
	}
	if raw == nil {
		return j, fmt.Errorf("%w: missing bid journal metadata", ErrInterruptedBidIntake)
	}
	if err = protocol.UnmarshalSSZ(&j, raw); err != nil {
		return j, fmt.Errorf("%w: invalid bid journal metadata: %w", ErrInterruptedBidIntake, err)
	}
	if j.Intake > IntakeComplete {
		return j, ErrInterruptedBidIntake
	}
	if j.Version != bidJournalVersion {
		return j, fmt.Errorf("%w: unsupported bid journal version %d", ErrInterruptedBidIntake, j.Version)
	}
	id, err := o.AuctionID()
	if err != nil {
		return j, err
	}
	if j.AuctionID != id {
		return j, fmt.Errorf("%w: bid journal auction mismatch", ErrInterruptedBidIntake)
	}
	return j, nil
}

// SetBidIntakePending synchronizes both boundaries of a collection pass.
// A second begin means the previous pass never proved its receipts complete.
func SetBidIntakePending(db ethdb.KeyValueStore, o protocol.Open, pending bool) error {
	j, err := ReadBidJournal(db, o)
	if err != nil {
		return err
	}
	if (j.Intake == IntakePending) == pending {
		return errors.New("unmatched bid intake boundary")
	}
	j.Intake = IntakeComplete
	if pending {
		j.Intake = IntakePending
	}
	raw, err := protocol.MarshalSSZ(&j)
	if err != nil {
		return err
	}
	return putSynced(db, auctionKey(bidJournalPrefix, o.Height, o.Attempt), raw)
}

const attemptPrefix = "attempt/"

func attemptKey(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte(attemptPrefix), height)
}

func ActiveAttempt(db ethdb.KeyValueReader, height, initial uint64) (uint64, error) {
	raw, err := readOptional(db, attemptKey(height))
	if err != nil {
		return 0, err
	}
	if raw == nil {
		return initial, nil
	}
	if len(raw) != 8 {
		return 0, errors.New("invalid attempt counter")
	}
	return binary.BigEndian.Uint64(raw), nil
}

func AdvanceAttempt(db ethdb.KeyValueStore, height, next uint64, discardUnsignedSelection bool) error {
	b := db.NewBatch()
	defer b.Close()
	if discardUnsignedSelection {
		selection := NewSigningSlot(protocol.SelectionSigning, height)
		if err := b.Delete(selection.intentKey()); err != nil {
			return err
		}
		if err := b.Delete(selection.unsignedKey()); err != nil {
			return err
		}
	}
	if err := b.Put(attemptKey(height), binary.BigEndian.AppendUint64(nil, next)); err != nil {
		return err
	}
	if err := b.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

type BidReceipt struct {
	At   uint64
	Bid  protocol.SignedBid
	Peer []byte `ssz-max:"64"`
}

// The first complete receipt consumes one unit even when verification fails.
// Preserve the provider together with the bytes and charge in one sync.
func StoreBidReceipts(db ethdb.KeyValueStore, height, attempt uint64, journal BidJournal, used map[uint64]uint64, receipts []BidReceipt) error {
	b := db.NewBatch()
	defer b.Close()
	for i := range receipts {
		raw, err := protocol.MarshalSSZ(&receipts[i])
		if err != nil {
			return err
		}
		key := binary.BigEndian.AppendUint64(auctionKey(bidReceiptPrefix, height, attempt), journal.Total+uint64(i))
		if err = b.Put(key, raw); err != nil {
			return err
		}
	}
	journal.Total += uint64(len(receipts))
	if err := journal.stage(b, height, attempt); err != nil {
		return err
	}
	for index, count := range used {
		if err := b.Put(proposalCountKey(height, attempt, index), binary.BigEndian.AppendUint64(nil, count)); err != nil {
			return err
		}
	}
	if err := b.Write(); err != nil {
		return err
	}
	return db.SyncKeyValue()
}

func BidReceipts(db ethdb.Iteratee, height, attempt uint64) ([]BidReceipt, error) {
	prefix := auctionKey(bidReceiptPrefix, height, attempt)
	iter := db.NewIterator(prefix, nil)
	defer iter.Release()
	var receipts []BidReceipt
	for iter.Next() {
		suffix := iter.Key()[len(prefix):]
		if len(suffix) != 8 || binary.BigEndian.Uint64(suffix) != uint64(len(receipts)) {
			return nil, errors.New("noncontiguous bid receipts")
		}
		var entry BidReceipt
		if err := protocol.UnmarshalSSZ(&entry, iter.Value()); err != nil {
			return nil, err
		}
		receipts = append(receipts, entry)
	}
	if err := iter.Error(); err != nil {
		return nil, err
	}
	return receipts, nil
}

func proposalCountKey(height, attempt, index uint64) []byte {
	return binary.BigEndian.AppendUint64(auctionKey(proposalWorkPrefix, height, attempt), index)
}

// Scan independently of the receipt rows. A member may have lost every row.
func ProposalCounts(db ethdb.Iteratee, height, attempt uint64) (map[uint64]uint64, error) {
	prefix := auctionKey(proposalWorkPrefix, height, attempt)
	it := db.NewIterator(prefix, nil)
	defer it.Release()
	counts := make(map[uint64]uint64)
	for it.Next() {
		suffix := it.Key()[len(prefix):]
		if len(suffix) != 8 || len(it.Value()) != 8 {
			return nil, errors.New("invalid proposal counter encoding")
		}
		counts[binary.BigEndian.Uint64(suffix)] = binary.BigEndian.Uint64(it.Value())
	}
	if err := it.Error(); err != nil {
		return nil, err
	}
	return counts, nil
}

func ProposalCount(db ethdb.KeyValueReader, height, attempt, index uint64) (uint64, error) {
	raw, err := readOptional(db, proposalCountKey(height, attempt, index))
	if err != nil || raw == nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, errors.New("invalid proposal counter")
	}
	return binary.BigEndian.Uint64(raw), nil
}

// Receipts in a closed earlier attempt and losing revisions of a current bid
// create no obligation to deliver the winning candidate.
func stageAuctionReceipts(db ethdb.KeyValueStore, batch ethdb.Batch, r *protocol.NativeReplay) error {
	auction, _ := r.Public().Body().Auction()
	active, err := ActiveAttempt(db, r.Public().Header().Height, protocol.FirstAttempt)
	if err != nil {
		return err
	}
	prefix := binary.BigEndian.AppendUint64([]byte(bidReceiptPrefix), r.Public().Header().Height)
	return visitRetiredRows(db, batch, prefix, func(k, v []byte) error {
		suffix := k[len(prefix):]
		if len(suffix) != 16 {
			return errors.New("invalid bid receipt")
		}
		attempt := binary.BigEndian.Uint64(suffix)
		if attempt > auction.Open.Attempt {
			return errors.New("receipt from an unresolved attempt")
		}
		// A later installed Open alone does not establish local closure.
		// Signing slots and delivery authorizations are checked independently.
		if attempt >= protocol.FirstAttempt && attempt < active && attempt < auction.Open.Attempt {
			return nil
		}
		var receipt BidReceipt
		if err := protocol.UnmarshalSSZ(&receipt, v); err != nil {
			return err
		}
		if attempt == auction.Open.Attempt {
			at := receipt.At
			// Intake persists the packet before consensus validates its bid.
			// A rejected packet creates no signing or delivery obligation.
			if at < auction.Open.OpenTime || at > auction.Open.BidDeadline {
				return errors.New("bid receipt differs from installed attempt")
			}
		}
		return nil
	})
}
