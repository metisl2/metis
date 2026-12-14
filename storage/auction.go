package storage

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

const bidReceiptPrefix = "bids/"
const proposalWorkPrefix = "bid-work/"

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

func bidPrefix(height, attempt uint64) []byte {
	prefix := binary.BigEndian.AppendUint64([]byte(bidReceiptPrefix), height)
	return binary.BigEndian.AppendUint64(prefix, attempt)
}

type BidReceipt struct {
	At   uint64
	Bid  protocol.SignedBid
	Peer []byte `ssz-max:"64"`
}

// The first complete receipt consumes one unit even when verification fails.
// Preserve the provider together with the bytes and charge in one sync.
func StoreBidReceipts(db ethdb.KeyValueStore, height, attempt, sequence uint64, used map[uint64]uint64, receipts []BidReceipt) error {
	b := db.NewBatch()
	defer b.Close()
	for i := range receipts {
		raw, err := protocol.MarshalSSZ(&receipts[i])
		if err != nil {
			return err
		}
		key := binary.BigEndian.AppendUint64(bidPrefix(height, attempt), sequence+uint64(i))
		if err = b.Put(key, raw); err != nil {
			return err
		}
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
	prefix := bidPrefix(height, attempt)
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
	return receipts, iter.Error()
}

func proposalCountKey(height, attempt, index uint64) []byte {
	key := binary.BigEndian.AppendUint64([]byte(proposalWorkPrefix), height)
	key = binary.BigEndian.AppendUint64(key, attempt)
	return binary.BigEndian.AppendUint64(key, index)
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
func stageAuctionReceipts(db ethdb.KeyValueStore, batch ethdb.Batch, r *protocol.ReplayRecord) error {
	prefix := binary.BigEndian.AppendUint64([]byte(bidReceiptPrefix), r.Open.Height)
	return visitRetiredRows(db, batch, prefix, func(k, v []byte) error {
		suffix := k[len(prefix):]
		if len(suffix) != 16 || len(v) < 8 {
			return errors.New("invalid bid receipt")
		}
		attempt := binary.BigEndian.Uint64(suffix)
		if attempt > r.Open.Attempt {
			return errors.New("receipt from an unresolved attempt")
		}
		var receipt BidReceipt
		if err := protocol.UnmarshalSSZ(&receipt, v); err != nil {
			return err
		}
		if attempt == r.Open.Attempt {
			at := receipt.At
			// Intake persists the packet before consensus validates its bid.
			// A rejected packet creates no signing or delivery obligation.
			if at < r.Open.OpenTime || at > r.Open.BidDeadline {
				return errors.New("bid receipt differs from installed attempt")
			}
		}
		return nil
	})
}
