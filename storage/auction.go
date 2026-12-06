package storage

import (
	"encoding/binary"
	"errors"

	"github.com/ethereum/go-ethereum/ethdb"

	"github.com/metisl2/metis/protocol"
)

func attemptKey(height uint64) []byte {
	return binary.BigEndian.AppendUint64([]byte("attempt/"), height)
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
	prefix := binary.BigEndian.AppendUint64([]byte("bids/"), height)
	return binary.BigEndian.AppendUint64(prefix, attempt)
}

type BidReceipt struct {
	At  uint64
	Bid protocol.SignedBid
}

func StoreBidReceipt(db ethdb.KeyValueStore, height, attempt, sequence, at uint64, entry protocol.SignedBid) error {
	raw, err := protocol.MarshalSSZ(&entry)
	if err != nil {
		return err
	}
	key := binary.BigEndian.AppendUint64(bidPrefix(height, attempt), sequence)
	return putSynced(db, key, append(binary.LittleEndian.AppendUint64(nil, at), raw...))
}

func BidReceipts(db ethdb.Iteratee, height, attempt uint64) ([]BidReceipt, error) {
	iter := db.NewIterator(bidPrefix(height, attempt), nil)
	defer iter.Release()
	var receipts []BidReceipt
	for iter.Next() {
		data := iter.Value()
		if len(data) < 8 {
			return nil, errors.New("truncated bid receipt")
		}
		entry := BidReceipt{At: binary.LittleEndian.Uint64(data)}
		if err := protocol.UnmarshalSSZ(&entry.Bid, data[8:]); err != nil {
			return nil, err
		}
		receipts = append(receipts, entry)
	}
	return receipts, iter.Error()
}

func proposalCountKey(height, attempt, index uint64) []byte {
	key := binary.BigEndian.AppendUint64([]byte("bid-work/"), height)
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

func StoreProposalCount(db ethdb.KeyValueStore, height, attempt, index, used uint64) error {
	return putSynced(db, proposalCountKey(height, attempt, index), binary.BigEndian.AppendUint64(nil, used))
}
